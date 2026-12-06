// Package mcp provides functionality for managing Model Context Protocol (MCP)
// clients within the Crush application.
package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/csync"
	mcpoauth "github.com/charmbracelet/crush/internal/oauth/mcp"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/charmbracelet/crush/internal/pubsub"
)

// parseLevel converts an MCP logging level string to a slog.Level. The
// entire MCP logging feature is deprecated per SEP-2577 but remains
// functional; servers may still send log notifications during the
// deprecation window.
func parseLevel(level string) slog.Level {
	switch level {
	case "info":
		return slog.LevelInfo
	case "notice":
		return slog.LevelInfo
	case "warning":
		return slog.LevelWarn
	default:
		return slog.LevelDebug
	}
}

var (
	sessions = csync.NewMap[string, *ClientSession]()
	states   = csync.NewMap[string, ClientInfo]()
	authURLs = csync.NewMap[string, *mcpoauth.Handler]()
	broker   = pubsub.NewBroker[Event]()
	initOnce sync.Once
	initDone = make(chan struct{})

	// IdleTimeout is how long an unused non-channel MCP server stays running
	// before its process is closed while keeping its cached tools registered.
	// A non-positive value disables idle sleeping.
	IdleTimeout = 5 * time.Minute

	// lazyMu guards on-demand initialization and idle-sleep bookkeeping.
	lazyMu            sync.Mutex
	lazyActive        bool
	lazyTriggered     bool
	lazyCtx           context.Context
	lazyCfg           *config.ConfigStore
	lazyForceStart    []string
	lazyLocalDisabled []string
	lazyDone          chan struct{}
	reaperStop        context.CancelFunc

	dormant      = csync.NewMap[string, bool]()
	sleeping     = csync.NewMap[string, bool]()
	lastUsed     = csync.NewMap[string, time.Time]()
	inFlightMu   sync.Mutex
	inFlight     = map[*ClientSession]int{}
	pendingClose = map[*ClientSession]string{}
	sessionNames = csync.NewMap[*ClientSession, string]()

	// lifecycleMus serializes per-server eligibility checks, generation bumps,
	// teardown/disable, and session publication without ever being held across
	// network or subprocess I/O. Lock order: renewLock -> lifecycleLock ->
	// lazyMu -> inFlightMu.
	lifecycleMusMu sync.Mutex
	lifecycleMus   = map[string]*sync.Mutex{}

	// initStarted records whether Initialize has been armed. WaitForInit only
	// blocks once initialization is expected; coordinators built outside app
	// startup never arm it and so must not wait forever. initArmedAt anchors
	// WaitForInitBudget's deadline: the budget is measured from arming, not
	// from each call, so sequential waiters share one deadline instead of
	// stacking fresh budgets.
	initMu      sync.Mutex
	initStarted bool
	initArmedAt time.Time

	// renewMus serializes lazy session renewals per server so concurrent tool
	// calls cannot race to rebuild the same session.
	renewMusMu sync.Mutex
	renewMus   = map[string]*sync.Mutex{}

	// gens hands out a per-server generation number. teardown bumps a
	// server's generation; an init goroutine captures it at launch and only
	// commits its session if the generation is still current. A config
	// change that restarts a server mid-connect thus invalidates the
	// in-flight attempt instead of letting it register a stale session.
	gens = csync.NewMap[string, uint64]()

	// suppressMus serializes browser-suppression per server so only one
	// remote (server-driven) OAuth flow is active for a server at a time.
	suppressMus = csync.NewMap[string, *sync.Mutex]()

	// newSession creates a client session. It is a seam so tests can exercise
	// renewal concurrency without spawning a real transport.
	newSession = createSession
)

// suppressBrowserKey marks a context as requesting the OAuth handler not
// open a local browser; the caller surfaces the authorization URL itself.
type suppressBrowserKey struct{}

// preserveOnErrorKey marks a wake-from-sleep session creation context so
// createSession returns connection errors to the caller instead of calling
// updateState(StateError) and erasing cached tool/prompt/resource schemas.
type preserveOnErrorKey struct{}

// ArmInit marks that MCP initialization is expected so WaitForInit blocks
// until it completes. Call this synchronously before launching Initialize in a
// goroutine; otherwise WaitForInit could observe the not-yet-started state and
// return early, letting the tool list be read before MCP tools register.
func ArmInit() {
	initMu.Lock()
	initStarted = true
	initArmedAt = time.Now()
	initMu.Unlock()
}

// DisarmInit undoes ArmInit so WaitForInit stops blocking and returns
// immediately. It exists for tests in other packages that arm the gate
// without ever running Initialize and must not leak a permanently-blocking
// gate into the rest of the test binary. Production code never needs it.
func DisarmInit() {
	initMu.Lock()
	initStarted = false
	initMu.Unlock()
}

// renewLock returns the per-server mutex used to serialize session renewals,
// creating it on first use.
func renewLock(name string) *sync.Mutex {
	renewMusMu.Lock()
	defer renewMusMu.Unlock()
	mu, ok := renewMus[name]
	if !ok {
		mu = &sync.Mutex{}
		renewMus[name] = mu
	}
	return mu
}

// lifecycleLock returns the per-server mutex guarding eligibility checks,
// generation changes, disable/teardown, and session publication.
func lifecycleLock(name string) *sync.Mutex {
	lifecycleMusMu.Lock()
	defer lifecycleMusMu.Unlock()
	mu, ok := lifecycleMus[name]
	if !ok {
		mu = &sync.Mutex{}
		lifecycleMus[name] = mu
	}
	return mu
}

// Close closes all MCP clients. This should be called during application shutdown.
func Close(ctx context.Context) error {
	stopIdleReaper()
	lazyMu.Lock()
	lazyActive = false
	lazyTriggered = false
	lazyCtx = nil
	lazyCfg = nil
	lazyForceStart = nil
	lazyLocalDisabled = nil
	lazyDone = nil
	lazyMu.Unlock()
	clearLazyMaps()

	var wg sync.WaitGroup
	for name, session := range sessions.Seq2() {
		wg.Go(func() {
			done := make(chan error, 1)
			go func() {
				done <- session.Close()
			}()
			select {
			case err := <-done:
				if err != nil &&
					!errors.Is(err, io.EOF) &&
					!errors.Is(err, context.Canceled) &&
					err.Error() != "signal: killed" {
					slog.Warn("Failed to shutdown MCP client", "name", name, "error", err)
				}
			case <-ctx.Done():
			}
		})
	}
	wg.Wait()
	// Clean up any remaining OAuth handlers.
	for _, h := range authURLs.Seq2() {
		h.Close()
	}
	broker.Shutdown()
	return nil
}

// InitializeLazy registers configured MCP servers without spawning non-channel
// server processes until EnsureStarted (or an explicit per-server call) needs
// them. Push-style channel servers still start immediately, and idle
// non-channel servers are put to sleep after IdleTimeout.
func InitializeLazy(ctx context.Context, permissions permission.Service, cfg *config.ConfigStore, forceStart, localDisabled []string) {
	lazyMu.Lock()
	lazyActive = true
	lazyTriggered = false
	lazyCtx = ctx
	lazyCfg = cfg
	lazyForceStart = slices.Clone(forceStart)
	lazyLocalDisabled = slices.Clone(localDisabled)
	lazyDone = nil
	lazyMu.Unlock()
	clearLazyMaps()
	startIdleReaper(ctx)

	for name, m := range cfg.Config().MCP {
		if slices.Contains(localDisabled, name) {
			updateState(name, StateDisabled, nil, nil, Counts{})
			slog.Debug("Skipping MCP disabled for this repository", "name", name)
			continue
		}
		if m.Disabled {
			if !slices.Contains(forceStart, name) {
				updateState(name, StateDisabled, nil, nil, Counts{})
				slog.Debug("Skipping disabled MCP", "name", name)
				continue
			}
		}
		if ChannelOptIn(m, cfg.Overrides().EnabledChannels, name) {
			goInitClient(ctx, cfg, name, m, nil)
			continue
		}
		dormant.Set(name, true)
	}
}

// NeedsLazyStart reports whether dormant on-demand MCP servers have not yet
// finished their initial on-demand startup. Returning true while startup is
// still in flight lets concurrent built-in turns join the same bounded wait
// instead of running before MCP tools register.
func NeedsLazyStart() bool {
	lazyMu.Lock()
	defer lazyMu.Unlock()
	if !lazyActive {
		return false
	}
	if !lazyTriggered {
		return true
	}
	if lazyDone == nil {
		return false
	}
	select {
	case <-lazyDone:
		return false
	default:
		return true
	}
}

// isLocallyDisabled reports whether name was disabled for this repository.
func isLocallyDisabled(name string) bool {
	lazyMu.Lock()
	defer lazyMu.Unlock()
	return slices.Contains(lazyLocalDisabled, name)
}

// EnsureStarted starts any dormant on-demand MCP servers once and waits up to
// InitWaitBudget for them to connect. It is a fast no-op when eager Initialize
// was used or after on-demand startup has already completed.
func EnsureStarted(ctx context.Context) error {
	lazyMu.Lock()
	if !lazyActive {
		lazyMu.Unlock()
		return nil
	}
	if !lazyTriggered {
		lazyTriggered = true
		cfg := lazyCfg
		appCtx := lazyCtx
		done := make(chan struct{})
		lazyDone = done
		ArmInit()
		lazyMu.Unlock()

		type startItem struct {
			name string
			cfg  config.MCPConfig
			gen  uint64
		}
		var toStart []startItem
		if cfg != nil {
			for name, m := range cfg.Config().MCP {
				lmu := lifecycleLock(name)
				lmu.Lock()
				lazyMu.Lock()
				locallyOff := slices.Contains(lazyLocalDisabled, name)
				forced := slices.Contains(lazyForceStart, name)
				lazyMu.Unlock()
				if locallyOff || (m.Disabled && !forced) {
					lmu.Unlock()
					continue
				}
				if info, ok := states.Get(name); ok && (info.State == StateConnected || info.State == StateStarting || info.State == StateDisabled) {
					lmu.Unlock()
					continue
				}
				dormant.Del(name)
				gen := currentGen(name)
				updateState(name, StateStarting, nil, nil, Counts{}, withPending(m))
				lmu.Unlock()
				toStart = append(toStart, startItem{name: name, cfg: m, gen: gen})
			}
		}

		go func() {
			var wg sync.WaitGroup
			for _, item := range toStart {
				wg.Add(1)
				goInitClientWithGen(appCtx, cfg, item.name, item.cfg, item.gen, &wg)
			}
			wg.Wait()
			// Close initDone before done so callers waiting on EnsureStarted
			// never race with tests or waiters touching initOnce/initDone.
			initOnce.Do(func() { close(initDone) })
			close(done)
		}()

		return waitDoneWithBudget(ctx, done, InitWaitBudget)
	}
	done := lazyDone
	lazyMu.Unlock()
	if done == nil {
		return nil
	}
	return waitDoneWithBudget(ctx, done, InitWaitBudget)
}

func waitDoneWithBudget(ctx context.Context, done <-chan struct{}, budget time.Duration) error {
	initMu.Lock()
	armedAt := initArmedAt
	initMu.Unlock()
	deadline := armedAt.Add(budget)
	if armedAt.IsZero() {
		deadline = time.Now().Add(budget)
	}
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	select {
	case <-done:
		return nil
	case <-waitCtx.Done():
		if err := ctx.Err(); err != nil {
			return err
		}
		slog.Warn("On-demand MCP initialization still pending after wait budget; continuing without unfinished servers", "budget", budget)
		return nil
	}
}

func clearLazyMaps() {
	for k := range dormant.Seq2() {
		dormant.Del(k)
	}
	for k := range sleeping.Seq2() {
		sleeping.Del(k)
	}
	for k := range lastUsed.Seq2() {
		lastUsed.Del(k)
	}
	inFlightMu.Lock()
	clear(inFlight)
	clear(pendingClose)
	inFlightMu.Unlock()
	for k := range sessionNames.Seq2() {
		sessionNames.Del(k)
	}
}

func startIdleReaper(ctx context.Context) {
	stopIdleReaper()
	timeout := IdleTimeout
	if timeout <= 0 {
		return
	}
	reaperCtx, cancel := context.WithCancel(ctx)
	lazyMu.Lock()
	reaperStop = cancel
	lazyMu.Unlock()
	interval := min(timeout/2, 30*time.Second)
	if interval < time.Second {
		interval = time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-reaperCtx.Done():
				return
			case now := <-ticker.C:
				reapIdle(now)
			}
		}
	}()
}

func stopIdleReaper() {
	lazyMu.Lock()
	cancel := reaperStop
	reaperStop = nil
	lazyMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// reapIdle closes non-channel MCP sessions that have been idle for at least
// IdleTimeout while keeping their discovered tool/prompt/resource schemas so
// the next call wakes them transparently.
func reapIdle(now time.Time) int {
	timeout := IdleTimeout
	if timeout <= 0 {
		return 0
	}
	slept := 0
	for name, sess := range sessions.Seq2() {
		if sess == nil || sess.channel {
			continue
		}
		mu := renewLock(name)
		mu.Lock()
		lmu := lifecycleLock(name)
		lmu.Lock()
		inFlightMu.Lock()
		cur, stillLive := sessions.Get(name)
		active := inFlight[cur]
		last, ok := lastUsed.Get(name)
		if !stillLive || cur != sess || cur.channel || active > 0 || !ok || now.Sub(last) < timeout {
			inFlightMu.Unlock()
			lmu.Unlock()
			mu.Unlock()
			continue
		}
		// Remove the session and mark sleeping atomically under lifecycleLock +
		// inFlightMu so no concurrent lease can attach to the closing session.
		sessions.Del(name)
		sessionNames.Del(cur)
		sleeping.Set(name, true)
		if info, hasState := states.Get(name); hasState && info.Client == cur {
			info.Client = nil
			states.Set(name, info)
		}
		inFlightMu.Unlock()
		lmu.Unlock()
		mu.Unlock()
		slog.Info("Putting idle MCP server to sleep", "name", name, "idle", now.Sub(last).Truncate(time.Second))
		closeSession(name, cur)
		slept++
	}
	return slept
}

func touchLastUsed(name string) {
	if name == "" {
		return
	}
	inFlightMu.Lock()
	lastUsed.Set(name, time.Now())
	inFlightMu.Unlock()
}

func touchLastUsedLocked(name string) {
	if name != "" {
		lastUsed.Set(name, time.Now())
	}
}

func recordLazyOverride(name string, disabled bool) {
	lazyMu.Lock()
	defer lazyMu.Unlock()
	if !lazyActive {
		return
	}
	if disabled {
		if !slices.Contains(lazyLocalDisabled, name) {
			lazyLocalDisabled = append(lazyLocalDisabled, name)
		}
		lazyForceStart = slices.DeleteFunc(lazyForceStart, func(s string) bool { return s == name })
	} else {
		lazyLocalDisabled = slices.DeleteFunc(lazyLocalDisabled, func(s string) bool { return s == name })
		if !slices.Contains(lazyForceStart, name) {
			lazyForceStart = append(lazyForceStart, name)
		}
	}
}

func isLazyDormantStart(cfg *config.ConfigStore, name string, m config.MCPConfig) bool {
	lazyMu.Lock()
	deferred := lazyActive && !lazyTriggered
	locallyOff := slices.Contains(lazyLocalDisabled, name)
	lazyMu.Unlock()
	if !deferred || locallyOff {
		return false
	}
	if ChannelOptIn(m, cfg.Overrides().EnabledChannels, name) {
		return false
	}
	if info, ok := states.Get(name); ok && info.State != StateDisabled {
		return false
	}
	dormant.Set(name, true)
	return true
}

func canWakeOnDemand(cfg *config.ConfigStore, name string) bool {
	if _, isSleeping := sleeping.Get(name); isSleeping {
		return true
	}
	if _, isDormant := dormant.Get(name); !isDormant {
		return false
	}
	if cfg == nil {
		return false
	}
	m, ok := cfg.Config().MCP[name]
	if !ok {
		return false
	}
	lazyMu.Lock()
	locallyOff := slices.Contains(lazyLocalDisabled, name)
	forced := slices.Contains(lazyForceStart, name)
	lazyMu.Unlock()
	if locallyOff || (m.Disabled && !forced) {
		return false
	}
	return true
}

// Initialize initializes MCP clients based on the provided configuration.
// forceStart lists config-disabled servers with a repository-scoped enabled
// override; they are started even though their config entry is disabled.
// localDisabled lists servers with a repository-scoped disabled override;
// they are not started.
func Initialize(ctx context.Context, permissions permission.Service, cfg *config.ConfigStore, forceStart, localDisabled []string) {
	ArmInit()
	slog.Info("Initializing MCP clients")
	start := time.Now()

	var wg sync.WaitGroup
	// Initialize states for all configured MCPs
	for name, m := range cfg.Config().MCP {
		if slices.Contains(localDisabled, name) {
			updateState(name, StateDisabled, nil, nil, Counts{})
			slog.Debug("Skipping MCP disabled for this repository", "name", name)
			continue
		}
		if m.Disabled {
			if !slices.Contains(forceStart, name) {
				updateState(name, StateDisabled, nil, nil, Counts{})
				slog.Debug("Skipping disabled MCP", "name", name)
				continue
			}
			slog.Info("Starting config-disabled MCP with repository enabled override", "name", name)
		}

		// Set initial starting state
		wg.Add(1)
		goInitClient(ctx, cfg, name, m, &wg)
	}
	wg.Wait()
	initOnce.Do(func() { close(initDone) })
	// Non-interactive runs wait for this to finish before sending a prompt, so
	// the total is the floor on their startup latency. Interactive runs do not
	// wait, but the total still explains when late-arriving tools show up.
	slog.Debug("Finished initializing MCP clients", "duration", time.Since(start).Truncate(time.Millisecond).String())
}

// WaitForInit blocks until MCP initialization is complete, i.e. until
// Initialize has finished and closed initDone. If initialization was never
// armed (ArmInit was not called, e.g. a coordinator built outside app
// startup), there is nothing to wait for and this returns nil immediately
// rather than blocking until ctx is cancelled.
func WaitForInit(ctx context.Context) error {
	initMu.Lock()
	started := initStarted
	initMu.Unlock()
	if !started {
		return nil
	}
	select {
	case <-initDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// InitWaitBudget bounds how long a message turn waits for MCP
// initialization before proceeding without the servers that have not
// finished. It is generously above a healthy stdio server's startup
// (uv/npx take a few seconds) but far below the per-server handshake
// timeouts (15s-120s): a server that wedges mid-handshake — e.g. one
// that never answers the SEP-2575 server/discover probe — must not
// make the whole app look dead while its timeout runs out.
const InitWaitBudget = 10 * time.Second

// WaitForInitBudget blocks like WaitForInit, but only until the budget —
// measured from when initialization was armed, not from this call —
// elapses. Anchoring the deadline at arming means the several sequential
// waiters on a turn's path (readyWg's tool build, then the turn itself)
// share one deadline instead of each stacking a fresh budget while a
// server is wedged, and turns arriving after the deadline don't wait at
// all. It returns nil both when initialization completed and when the
// budget elapsed first — in the latter case the caller proceeds with
// whatever servers have registered so far, and stragglers appear on a
// later turn once they finish. The caller's own context ending is still
// reported as an error.
func WaitForInitBudget(ctx context.Context, budget time.Duration) error {
	initMu.Lock()
	started := initStarted
	armedAt := initArmedAt
	initMu.Unlock()
	if !started {
		return nil
	}
	waitCtx, cancel := context.WithDeadline(ctx, armedAt.Add(budget))
	defer cancel()
	if err := WaitForInit(waitCtx); err == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	slog.Warn("MCP initialization still pending after wait budget; continuing without unfinished servers", "budget", budget)
	return nil
}

// InitializeSingle initializes a single MCP client by name.
func InitializeSingle(ctx context.Context, name string, cfg *config.ConfigStore) error {
	m, exists := cfg.Config().MCP[name]
	if !exists {
		return fmt.Errorf("mcp '%s' not found in configuration", name)
	}

	if m.Disabled {
		updateState(name, StateDisabled, nil, nil, Counts{})
		slog.Debug("Skipping disabled MCP", "name", name)
		return nil
	}

	return initClient(ctx, cfg, name, m, currentGen(name), cfg.Resolver())
}

// InitializeSingleForced starts the named MCP client even when its config
// entry is disabled. Used by the repository-scoped "Toggle MCPs" override.
// The startup counterpart is the forceStart argument of Initialize, which
// replays the persisted enabled overrides. Config files are not touched.
func InitializeSingleForced(ctx context.Context, name string, cfg *config.ConfigStore) error {
	m, exists := cfg.Config().MCP[name]
	if !exists {
		return fmt.Errorf("mcp '%s' not found in configuration", name)
	}
	lmu := lifecycleLock(name)
	lmu.Lock()
	dormant.Del(name)
	sleeping.Del(name)
	recordLazyOverride(name, false)
	gen := currentGen(name)
	lmu.Unlock()

	return initClient(ctx, cfg, name, m, gen, cfg.Resolver())
}

// persistOAuthToken saves the OAuth token from a session to the global
// config so it survives restarts.

// SetConfigDisabled persists the disabled flag of a single MCP server in
// the given config scope and applies the change to the running client:
// disabling tears the connection down, enabling starts it even if it was
// disabled before. A repository-scoped override takes precedence, so when
// localOverride is set only the config is written.
func SetConfigDisabled(ctx context.Context, cfg *config.ConfigStore, scope config.Scope, name string, disabled, localOverride bool) error {
	if err := cfg.SetMCPServerDisabledConfig(scope, name, disabled); err != nil {
		return err
	}
	if localOverride {
		return nil
	}
	if disabled {
		return DisableSingle(cfg, name)
	}
	return InitializeSingle(ctx, name, cfg)
}

// SetLocalDisabled applies a repository-scoped toggle to the running
// client: disabling tears the connection down, enabling starts it even if
// its config entry is disabled. Persisting the override is the caller's job.
func SetLocalDisabled(ctx context.Context, cfg *config.ConfigStore, name string, disabled bool) error {
	if disabled {
		return disableSingle(cfg, name, true)
	}
	return InitializeSingleForced(ctx, name, cfg)
}

// DisableSingle disables and closes a single MCP client by name.
func DisableSingle(cfg *config.ConfigStore, name string) error {
	return disableSingle(cfg, name, false)
}

func disableSingle(cfg *config.ConfigStore, name string, localOverride bool) error {
	// Record any repository-scoped override, bump the generation, detach the
	// live session, and mark StateDisabled atomically under lifecycleLock(name)
	// so no concurrent EnsureStarted, Reinitialize, or connectAndRegister can
	// publish a session after disable.
	lmu := lifecycleLock(name)
	lmu.Lock()
	lazyMu.Lock()
	if lazyActive {
		if localOverride && !slices.Contains(lazyLocalDisabled, name) {
			lazyLocalDisabled = append(lazyLocalDisabled, name)
		}
		lazyForceStart = slices.DeleteFunc(lazyForceStart, func(s string) bool { return s == name })
	}
	lazyMu.Unlock()
	oldSess := detachServerLocked(name)
	updateState(name, StateDisabled, nil, nil, Counts{})
	lmu.Unlock()

	if oldSess != nil {
		closeSession(name, oldSess)
	}
	slog.Info("Disabled MCP client", "name", name)
	return nil
}
