package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/charmbracelet/crush/internal/config"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

func (s *ClientSession) beginUse() string {
	inFlightMu.Lock()
	defer inFlightMu.Unlock()
	name, ok := sessionNames.Get(s)
	if !ok || name == "" {
		return ""
	}
	inFlight[s]++
	touchLastUsedLocked(name)
	return name
}

func (s *ClientSession) endUse(name string) {
	if name == "" {
		return
	}
	var closeName string
	inFlightMu.Lock()
	if inFlight[s] > 1 {
		inFlight[s]--
	} else {
		delete(inFlight, s)
		if n, ok := pendingClose[s]; ok {
			delete(pendingClose, s)
			closeName = n
		}
	}
	touchLastUsedLocked(name)
	inFlightMu.Unlock()
	if closeName != "" {
		closeSession(closeName, s)
	}
}

// closeOrDeferSession closes s immediately when no caller holds a lease on it,
// or defers closing until the last active lease releases so an in-flight RPC
// never loses its transport mid-call.
func closeOrDeferSession(name string, s *ClientSession) {
	if s == nil {
		return
	}
	inFlightMu.Lock()
	if inFlight[s] > 0 {
		pendingClose[s] = name
		inFlightMu.Unlock()
		return
	}
	delete(pendingClose, s)
	inFlightMu.Unlock()
	closeSession(name, s)
}

// leaseLiveSession acquires an in-flight lease on the currently registered
// session for name so reapIdle cannot close it until release runs.
func leaseLiveSession(name string) (*ClientSession, func()) {
	inFlightMu.Lock()
	sess, ok := sessions.Get(name)
	if !ok || sess == nil {
		inFlightMu.Unlock()
		return nil, nil
	}
	inFlight[sess]++
	touchLastUsedLocked(name)
	inFlightMu.Unlock()
	return sess, makeSessionRelease(name, sess)
}

func makeSessionRelease(name string, sess *ClientSession) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			var closeName string
			inFlightMu.Lock()
			if inFlight[sess] > 1 {
				inFlight[sess]--
			} else {
				delete(inFlight, sess)
				if n, ok := pendingClose[sess]; ok {
					delete(pendingClose, sess)
					closeName = n
				}
			}
			touchLastUsedLocked(name)
			inFlightMu.Unlock()
			if closeName != "" {
				closeSession(closeName, sess)
			}
		})
	}
}

func (s *ClientSession) CallTool(ctx context.Context, params *sdkmcp.CallToolParams) (*sdkmcp.CallToolResult, error) {
	name := s.beginUse()
	defer s.endUse(name)
	return s.ClientSession.CallTool(ctx, params)
}

func (s *ClientSession) GetPrompt(ctx context.Context, params *sdkmcp.GetPromptParams) (*sdkmcp.GetPromptResult, error) {
	name := s.beginUse()
	defer s.endUse(name)
	return s.ClientSession.GetPrompt(ctx, params)
}

func (s *ClientSession) ReadResource(ctx context.Context, params *sdkmcp.ReadResourceParams) (*sdkmcp.ReadResourceResult, error) {
	name := s.beginUse()
	defer s.endUse(name)
	return s.ClientSession.ReadResource(ctx, params)
}

func (s *ClientSession) ListResources(ctx context.Context, params *sdkmcp.ListResourcesParams) (*sdkmcp.ListResourcesResult, error) {
	name := s.beginUse()
	defer s.endUse(name)
	return s.ClientSession.ListResources(ctx, params)
}

// initClient initializes a single MCP client with the given configuration.
// gen is the server generation captured when the attempt was launched; the
// resulting session is only committed if the generation is still current, so
// a config change that restarts the server mid-connect discards this attempt.
func initClient(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, gen uint64, resolver config.VariableResolver) error {
	lmu := lifecycleLock(name)
	lmu.Lock()
	if currentGen(name) != gen {
		lmu.Unlock()
		return context.Canceled
	}
	// OAuth MCPs without a usable cached token require user interaction
	// (browser auth). If a cached token exists with an access token
	// (even if expired), try connecting first so the SDK can attempt a
	// silent refresh. Only defer to the UI if no token is available at
	// all or the token is structurally invalid (empty access token).
	if m.OAuth && m.Type == config.MCPHttp && !hasUsableToken(m.OAuthToken) {
		updateState(name, StateNeedsAuth, nil, nil, Counts{})
		clearMCPData(name)
		lmu.Unlock()
		if m.OAuthToken != nil {
			clearOAuthToken(cfg, name)
		}
		slog.Info("MCP server requires OAuth authentication", "name", name)
		return nil
	}
	updateState(name, StateStarting, nil, nil, Counts{}, withPending(m))
	lmu.Unlock()

	_, err := connectAndRegister(ctx, cfg, name, m, gen, resolver, ChannelOptIn(m, cfg.Overrides().EnabledChannels, name))
	if err != nil {
		if errors.Is(err, context.Canceled) && currentGen(name) != gen {
			return context.Canceled
		}
		// If an OAuth MCP fails because the saved token is no longer
		// valid (e.g. refresh token expired or revoked) or no token
		// could be obtained, clear the stale token and prompt the user
		// to re-authenticate instead of leaving the server stuck in
		// StateError.
		if m.OAuth && m.Type == config.MCPHttp && isOAuthInitErr(err) {
			lmu.Lock()
			if currentGen(name) != gen {
				lmu.Unlock()
				return context.Canceled
			}
			updateState(name, StateNeedsAuth, nil, nil, Counts{})
			clearMCPData(name)
			lmu.Unlock()
			if m.OAuthToken != nil {
				clearOAuthToken(cfg, name)
			}
			slog.Info("MCP OAuth token is no longer valid, re-authentication required", "name", name, "error", err)
			return nil
		}
		lmu.Lock()
		if currentGen(name) != gen {
			lmu.Unlock()
			return context.Canceled
		}
		updateState(name, StateError, err, nil, Counts{})
		lmu.Unlock()
		return err
	}
	return nil
}

// connectAndRegister creates a session, lists tools and prompts,
// registers them in global state, and transitions to StateConnected.
// Returns the session so callers can perform post-processing (e.g.
// token persistence).
//
// gen is the generation captured when this attempt was launched. If the
// server was torn down since (generation bumped), the freshly built session
// is closed and discarded instead of being registered over whatever the
// newer attempt is doing. Publication is serialized under lifecycleLock(name)
// with DisableSingle and Reinitialize so a disabled server cannot come back.
func connectAndRegister(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, gen uint64, resolver config.VariableResolver, channelOptIn bool) (*ClientSession, error) {
	connectCtx := context.WithValue(ctx, preserveOnErrorKey{}, true)
	session, err := newSession(connectCtx, cfg, name, m, resolver, channelOptIn)
	if err != nil {
		return nil, err
	}

	if currentGen(name) != gen {
		slog.Debug("Discarding stale MCP session after config change", "name", name)
		closeSession(name, session)
		return nil, context.Canceled
	}

	tools, err := getTools(ctx, session)
	if err != nil {
		closeSession(name, session)
		if currentGen(name) != gen {
			return nil, context.Canceled
		}
		slog.Error("Error listing tools", "error", err)
		return nil, err
	}

	prompts, err := getPrompts(ctx, session)
	if err != nil {
		closeSession(name, session)
		if currentGen(name) != gen {
			return nil, context.Canceled
		}
		slog.Error("Error listing prompts", "error", err)
		return nil, err
	}

	// Atomically check generation and publish session/tools/prompts/state under
	// lifecycleLock(name) so DisableSingle or Reinitialize cannot interleave.
	lmu := lifecycleLock(name)
	lmu.Lock()
	if currentGen(name) != gen {
		lmu.Unlock()
		slog.Debug("Discarding stale MCP session after config change", "name", name)
		closeSession(name, session)
		return nil, context.Canceled
	}
	toolCount := updateTools(cfg, name, tools)
	updatePrompts(name, prompts)
	inFlightMu.Lock()
	sessions.Set(name, session)
	sessionNames.Set(session, name)
	dormant.Del(name)
	sleeping.Del(name)
	touchLastUsedLocked(name)
	inFlightMu.Unlock()

	updateState(name, StateConnected, nil, session, Counts{
		Tools:   toolCount,
		Prompts: len(prompts),
	}, withConfig(m))
	lmu.Unlock()

	return session, nil
}

// goInitClient launches initClient in a goroutine with panic recovery.
// Shared by Initialize and Reinitialize so the panic-to-state policy
// lives in one place. wg, if non-nil, is Done when the attempt finishes
// (success or failure); Initialize uses it to await startup. The goroutine
// captures the server's generation at launch so a concurrent teardown
// invalidates its result rather than letting it register a stale session.
func goInitClient(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, wg *sync.WaitGroup) {
	goInitClientWithGen(ctx, cfg, name, m, currentGen(name), wg)
}

func goInitClientWithGen(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, gen uint64, wg *sync.WaitGroup) {
	go func() {
		if wg != nil {
			defer wg.Done()
		}
		defer func() {
			if r := recover(); r != nil {
				var err error
				switch v := r.(type) {
				case error:
					err = v
				case string:
					err = fmt.Errorf("panic: %s", v)
				default:
					err = fmt.Errorf("panic: %v", v)
				}
				updateState(name, StateError, err, nil, Counts{})
				slog.Error("Panic in MCP client initialization", "error", err, "name", name)
			}
		}()
		start := time.Now()
		err := initClient(ctx, cfg, name, m, gen, cfg.Resolver())
		slog.Debug(
			"MCP client initialization finished",
			"name", name,
			"duration", time.Since(start).Truncate(time.Millisecond).String(),
			"error", err,
		)
	}()
}

// currentGen returns a server's current generation without bumping it.
func currentGen(name string) uint64 {
	g, _ := gens.Get(name)
	return g
}

// detachServerLocked bumps name's generation, removes any live session and lazy
// markers under inFlightMu, and clears cached MCP data. Callers MUST hold
// lifecycleLock(name) and close any returned session AFTER unlocking.
func detachServerLocked(name string) *ClientSession {
	g, _ := gens.Get(name)
	gens.Set(name, g+1)
	inFlightMu.Lock()
	session, ok := sessions.Take(name)
	if ok {
		sessionNames.Del(session)
	}
	dormant.Del(name)
	sleeping.Del(name)
	lastUsed.Del(name)
	inFlightMu.Unlock()
	clearMCPData(name)
	if !ok {
		return nil
	}
	return session
}

// teardown closes a server's session and clears its tools, prompts,
// resources, and auth state, then bumps the server's generation so any
// in-flight initialization for it is discarded on commit. It leaves the
// states entry intact; callers decide whether to delete or update it.
func teardown(name string) {
	lmu := lifecycleLock(name)
	lmu.Lock()
	session := detachServerLocked(name)
	lmu.Unlock()
	if session != nil {
		closeSession(name, session)
	}
}

func getOrRenewClient(ctx context.Context, cfg *config.ConfigStore, name string) (*ClientSession, error) {
	sess, release, err := leaseOrRenewClient(ctx, cfg, name)
	if release != nil {
		release()
	}
	return sess, err
}

// leaseOrRenewClient returns a live session together with a release function
// holding an in-flight lease on that exact *ClientSession from lookup through
// RPC completion, so reapIdle cannot close it while the caller uses it.
func leaseOrRenewClient(ctx context.Context, cfg *config.ConfigStore, name string) (*ClientSession, func(), error) {
	m := cfg.Config().MCP[name]
	timeout := mcpTimeout(m)

	// Fast path: hold one lease on the exact session across ping and return it
	// directly to the caller so reapIdle cannot evict it between ping and RPC.
	if sess, release := leaseLiveSession(name); sess != nil {
		pingErr := pingSession(ctx, sess, timeout)
		if pingErr == nil {
			return sess, release, nil
		}
		release()
		// If the caller canceled its own context, do not blame or tear down the
		// shared session.
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
	}

	// Serialize renewals per server. Two concurrent tool calls can both
	// observe a dead session and race to rebuild it: one may close the
	// session the other just registered, or overwrite and leak a live
	// replacement. Under this lock only the first arrival rebuilds; later
	// arrivals re-check and reuse the healthy result.
	mu := renewLock(name)
	mu.Lock()
	defer mu.Unlock()

	// Under the lock the map is stable: any in-flight renewal has finished and
	// either re-registered its session or failed and left none.
	wasSleeping := false
	var gen uint64
	if sess, release := leaseLiveSession(name); sess != nil {
		// A concurrent goroutine may have already renewed the session while we
		// waited for the lock. Reuse it (keeping the lease) if healthy.
		pingErr := pingSession(ctx, sess, timeout)
		if pingErr == nil {
			return sess, release, nil
		}
		release()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}

		lmu := lifecycleLock(name)
		lmu.Lock()
		// Verify sess is still the current registered session before marking
		// StateError or capturing gen: if DisableSingle or Reinitialize
		// detached sess while pingSession ran, abort instead of capturing the
		// post-disable generation and resurrecting a disabled server.
		cur, stillLive := sessions.Get(name)
		if !stillLive || cur != sess {
			lmu.Unlock()
			return nil, nil, fmt.Errorf("mcp '%s' not available", name)
		}
		state, _ := states.Get(name)
		// StateError detaches the unhealthy session immediately (stopping new
		// leases) and defers closing it until any active RPC leases finish.
		updateState(name, StateError, maybeTimeoutErr(pingErr, timeout), sess, state.Counts)
		gen = currentGen(name)
		lmu.Unlock()
	} else {
		lmu := lifecycleLock(name)
		lmu.Lock()
		_, wasSleeping = sleeping.Get(name)
		if !canWakeOnDemand(cfg, name) {
			lmu.Unlock()
			return nil, nil, fmt.Errorf("mcp '%s' not available", name)
		}
		gen = currentGen(name)
		lmu.Unlock()
	}

	// Always pass preserveOnErrorKey so createSession lets this lifecycle
	// caller decide whether to keep a sleeping server's cached schemas or
	// transition to StateError under lifecycleLock(name).
	connectCtx := context.WithValue(ctx, preserveOnErrorKey{}, true)
	newSess, err := newSession(connectCtx, cfg, name, m, cfg.Resolver(), ChannelOptIn(m, cfg.Overrides().EnabledChannels, name))
	if err != nil {
		lmu := lifecycleLock(name)
		lmu.Lock()
		if currentGen(name) != gen {
			lmu.Unlock()
			return nil, nil, context.Canceled
		}
		// Only transition to StateNeedsAuth and clear cached schemas on a
		// confirmed OAuth authentication error; transient HTTP/timeout failures
		// while waking a sleeping OAuth server preserve its cache for retry.
		if m.OAuth && m.Type == config.MCPHttp && isOAuthInitErr(err) {
			sleeping.Del(name)
			clearMCPData(name)
			updateState(name, StateNeedsAuth, nil, nil, Counts{})
			lmu.Unlock()
			if m.OAuthToken != nil {
				clearOAuthToken(cfg, name)
			}
			slog.Info("MCP OAuth session expired, re-authentication required", "name", name, "error", err)
			return nil, nil, err
		}
		// Keep a sleeping server's cached schemas and sleeping flag on a
		// transient wake error so the next call can retry transparently.
		if !wasSleeping {
			updateState(name, StateError, err, nil, Counts{})
		}
		lmu.Unlock()
		return nil, nil, err
	}

	if currentGen(name) != gen {
		closeSession(name, newSess)
		return nil, nil, context.Canceled
	}

	// Discover tools, prompts, and resources before writing to the shared
	// registries so a transient wake error on a sleeping server never wipes
	// its cached schemas.
	tools, err := getTools(ctx, newSess)
	if err != nil {
		closeSession(name, newSess)
		lmu := lifecycleLock(name)
		lmu.Lock()
		if currentGen(name) != gen {
			lmu.Unlock()
			return nil, nil, context.Canceled
		}
		if !wasSleeping {
			updateState(name, StateError, err, nil, Counts{})
		}
		lmu.Unlock()
		return nil, nil, err
	}

	prompts, err := getPrompts(ctx, newSess)
	if err != nil {
		closeSession(name, newSess)
		lmu := lifecycleLock(name)
		lmu.Lock()
		if currentGen(name) != gen {
			lmu.Unlock()
			return nil, nil, context.Canceled
		}
		if !wasSleeping {
			updateState(name, StateError, err, nil, Counts{})
		}
		lmu.Unlock()
		return nil, nil, err
	}

	resources, err := getResources(ctx, newSess)
	if err != nil {
		closeSession(name, newSess)
		lmu := lifecycleLock(name)
		lmu.Lock()
		if currentGen(name) != gen {
			lmu.Unlock()
			return nil, nil, context.Canceled
		}
		if !wasSleeping {
			updateState(name, StateError, err, nil, Counts{})
		}
		lmu.Unlock()
		return nil, nil, err
	}

	// Atomically verify generation, publish registries/session, and acquire the
	// caller's in-flight lease under lifecycleLock(name) + inFlightMu.
	lmu := lifecycleLock(name)
	lmu.Lock()
	if currentGen(name) != gen {
		lmu.Unlock()
		closeSession(name, newSess)
		return nil, nil, context.Canceled
	}

	var counts Counts
	counts.Tools = updateTools(cfg, name, tools)
	updatePrompts(name, prompts)
	counts.Prompts = len(prompts)
	counts.Resources = updateResources(name, resources)

	inFlightMu.Lock()
	sessions.Set(name, newSess)
	sessionNames.Set(newSess, name)
	inFlight[newSess]++
	dormant.Del(name)
	sleeping.Del(name)
	touchLastUsedLocked(name)
	inFlightMu.Unlock()
	updateState(name, StateConnected, nil, newSess, counts, withConfig(m))
	lmu.Unlock()
	return newSess, makeSessionRelease(name, newSess), nil
}

// pingSession pings a session with the server's configured timeout.
func pingSession(ctx context.Context, s *ClientSession, timeout time.Duration) error {
	pingCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := s.Ping(pingCtx, nil)
	// MethodNotFound means the server answered; it just doesn't implement ping.
	var wireErr *jsonrpc.Error
	if errors.As(err, &wireErr) && wireErr.Code == jsonrpc.CodeMethodNotFound {
		return nil
	}
	return err
}

// closeSession closes an MCP session, logging only unexpected errors. EOF,
// context cancellation, and a killed child are the ordinary result of tearing
// a session down and are not worth surfacing.
func closeSession(name string, s *ClientSession) {
	if err := s.Close(); err != nil &&
		!errors.Is(err, io.EOF) &&
		!errors.Is(err, context.Canceled) &&
		err.Error() != "signal: killed" {
		slog.Warn("Error closing MCP session", "name", name, "error", err)
	}
}
