package chatsearch

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/crush/internal/agent/providers"
	"github.com/charmbracelet/crush/internal/config"
)

const (
	// DefaultModel is Tinfoil's OpenAI-compatible embedding model.
	DefaultModel        = "nomic-embed-text"
	defaultTinfoilBase  = "https://inference.tinfoil.sh/v1"
	maxEmbedBatchItems  = 24
	maxEmbedBatchChars  = 24000
	maxEmbedRetries     = 6
	baseRetryDelay      = 2 * time.Second
	maxRetryDelay       = 60 * time.Second
	embedRequestTimeout = 30 * time.Second
)

var (
	// ErrNoTinfoilKey reports that no enabled Tinfoil account with an API key is configured.
	ErrNoTinfoilKey = errors.New("no Tinfoil API key configured")
	// ErrTinfoilQuota reports that the Tinfoil account or API key hit a quota or spending cap.
	ErrTinfoilQuota = errors.New("tinfoil embeddings quota reached")
	// ErrRateLimited reports that a shared rate-limit cooldown exceeds the caller's deadline.
	ErrRateLimited = errors.New("tinfoil embeddings rate limited")
)

// Embedder turns input strings into unit-normalized embedding vectors.
type Embedder interface {
	Embed(ctx context.Context, inputs []string) ([][]float32, error)
	Model() string
}

// TinfoilEmbedder calls Tinfoil's enclave-verified /v1/embeddings endpoint.
type TinfoilEmbedder struct {
	model      string
	cfgFunc    func() *config.Config
	httpClient func(baseURL string) (*http.Client, error)

	mu             sync.Mutex
	rateLimitUntil time.Time
	cooldownHits   int

	// Optional test hooks; nil in production.
	nowFn   func() time.Time
	sleepFn func(ctx context.Context, d time.Duration) bool
}

// NewTinfoilEmbedder constructs an embedder backed by the active Tinfoil account.
func NewTinfoilEmbedder(cfgFunc func() *config.Config) *TinfoilEmbedder {
	return &TinfoilEmbedder{
		model:      DefaultModel,
		cfgFunc:    cfgFunc,
		httpClient: providers.TinfoilHTTPClient,
	}
}

func (e *TinfoilEmbedder) Model() string {
	return cmp.Or(e.model, DefaultModel)
}

func (e *TinfoilEmbedder) credentials() (baseURL, apiKey string, err error) {
	if e.cfgFunc == nil {
		return "", "", ErrNoTinfoilKey
	}
	cfg := e.cfgFunc()
	if cfg == nil || cfg.Providers == nil {
		return "", "", ErrNoTinfoilKey
	}
	// Prefer an enabled Tinfoil account with a resolved API key.
	for id, pc := range cfg.Providers.Seq2() {
		pc.ID = id
		if pc.Disable || !config.IsTinfoilProvider(pc) {
			continue
		}
		key := strings.TrimSpace(pc.APIKey)
		if key == "" {
			continue
		}
		if strings.HasPrefix(key, "$") {
			continue
		}
		base := strings.TrimRight(cmp.Or(pc.BaseURL, defaultTinfoilBase), "/")
		return base, key, nil
	}
	return "", "", ErrNoTinfoilKey
}

// Embed sends inputs in batches to Tinfoil's /v1/embeddings endpoint and
// returns unit-normalized float32 vectors in matching order.
func (e *TinfoilEmbedder) Embed(ctx context.Context, inputs []string) ([][]float32, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	baseURL, apiKey, err := e.credentials()
	if err != nil {
		return nil, err
	}
	clientFn := e.httpClient
	if clientFn == nil {
		clientFn = providers.TinfoilHTTPClient
	}
	client, err := clientFn(baseURL)
	if err != nil {
		return nil, err
	}

	out := make([][]float32, 0, len(inputs))
	for i := 0; i < len(inputs); {
		j := i
		chars := 0
		for j < len(inputs) && (j-i) < maxEmbedBatchItems {
			n := len(inputs[j])
			if j > i && chars+n > maxEmbedBatchChars {
				break
			}
			chars += n
			j++
		}
		vecs, err := e.embedBatch(ctx, client, baseURL+"/embeddings", apiKey, inputs[i:j])
		if err != nil {
			return nil, err
		}
		out = append(out, vecs...)
		i = j
	}
	return out, nil
}

type embedRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embedResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	} `json:"error,omitempty"`
}

func (e *TinfoilEmbedder) now() time.Time {
	if e.nowFn != nil {
		return e.nowFn()
	}
	return time.Now()
}

func (e *TinfoilEmbedder) sleep(ctx context.Context, d time.Duration) bool {
	if e.sleepFn != nil {
		return e.sleepFn(ctx, d)
	}
	return sleepRetry(ctx, d)
}

// CooldownHits returns how many times this embedder has observed HTTP 429.
func (e *TinfoilEmbedder) CooldownHits() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cooldownHits
}

func (e *TinfoilEmbedder) noteRateLimit(wait time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	until := e.now().Add(wait)
	if until.After(e.rateLimitUntil) {
		e.rateLimitUntil = until
	}
	e.cooldownHits++
}

func (e *TinfoilEmbedder) waitForCooldown(ctx context.Context) error {
	e.mu.Lock()
	until := e.rateLimitUntil
	e.mu.Unlock()
	now := e.now()
	if !until.After(now) {
		return nil
	}
	wait := until.Sub(now)
	if deadline, ok := ctx.Deadline(); ok && now.Add(wait).After(deadline) {
		return ErrRateLimited
	}
	if !e.sleep(ctx, wait) {
		return ctx.Err()
	}
	return nil
}

func (e *TinfoilEmbedder) embedBatch(ctx context.Context, client *http.Client, endpoint, apiKey string, batch []string) ([][]float32, error) {
	payload, err := json.Marshal(embedRequest{
		Model: e.Model(),
		Input: batch,
	})
	if err != nil {
		return nil, err
	}

	var lastErr error
	for attempt := range maxEmbedRetries {
		if err := e.waitForCooldown(ctx); err != nil {
			return nil, err
		}
		reqCtx, cancel := context.WithTimeout(ctx, embedRequestTimeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			cancel()
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+apiKey)

		resp, err := client.Do(req)
		if err != nil {
			cancel()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = err
			if attempt < maxEmbedRetries-1 && !e.sleep(ctx, time.Duration(attempt+1)*time.Second) {
				return nil, ctx.Err()
			}
			continue
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		cancel()
		if readErr != nil {
			return nil, readErr
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			if isQuotaError(body) {
				return nil, ErrTinfoilQuota
			}
			lastErr = fmt.Errorf("tinfoil embeddings HTTP %d", resp.StatusCode)
			wait := retryAfterDelay(resp.Header, attempt, e.now())
			e.noteRateLimit(wait)
			if attempt == maxEmbedRetries-1 {
				break
			}
			continue
		}
		if resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("tinfoil embeddings HTTP %d", resp.StatusCode)
			if attempt == maxEmbedRetries-1 {
				break
			}
			wait := retryAfterDelay(resp.Header, attempt, e.now())
			if !e.sleep(ctx, wait) {
				return nil, ctx.Err()
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("tinfoil embeddings HTTP %d", resp.StatusCode)
		}

		var parsed embedResponse
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("decoding tinfoil embeddings: %w", err)
		}
		if parsed.Error != nil && parsed.Error.Message != "" {
			return nil, fmt.Errorf("tinfoil embeddings error")
		}
		if len(parsed.Data) != len(batch) {
			return nil, fmt.Errorf("tinfoil embeddings returned %d vectors for %d inputs", len(parsed.Data), len(batch))
		}
		vecs := make([][]float32, len(batch))
		seen := make([]bool, len(batch))
		wantDim := 0
		for _, item := range parsed.Data {
			if item.Index < 0 || item.Index >= len(batch) {
				return nil, fmt.Errorf("tinfoil embeddings returned out-of-range index %d", item.Index)
			}
			if seen[item.Index] {
				return nil, fmt.Errorf("tinfoil embeddings returned duplicate index %d", item.Index)
			}
			if len(item.Embedding) == 0 {
				return nil, fmt.Errorf("tinfoil embeddings returned empty vector at index %d", item.Index)
			}
			if wantDim == 0 {
				wantDim = len(item.Embedding)
			} else if len(item.Embedding) != wantDim {
				return nil, fmt.Errorf("tinfoil embeddings returned mismatched vector length %d (want %d)", len(item.Embedding), wantDim)
			}
			seen[item.Index] = true
			vecs[item.Index] = normalizeVector(item.Embedding)
		}
		return vecs, nil
	}
	return nil, lastErr
}

func isQuotaError(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	var parsed embedResponse
	if err := json.Unmarshal(body, &parsed); err == nil && parsed.Error != nil {
		code := strings.ToLower(strings.TrimSpace(parsed.Error.Code))
		typ := strings.ToLower(strings.TrimSpace(parsed.Error.Type))
		if code == "insufficient_quota" || typ == "insufficient_quota" {
			return true
		}
		msg := strings.ToLower(parsed.Error.Message)
		if strings.Contains(msg, "insufficient_quota") ||
			strings.Contains(msg, "insufficient quota") ||
			strings.Contains(msg, "out of credit") ||
			strings.Contains(msg, "spending limit") ||
			strings.Contains(msg, "max_cost") ||
			strings.Contains(msg, "max_input_tokens") {
			return true
		}
		return false
	}
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "insufficient_quota") || strings.Contains(lower, "insufficient quota")
}

func retryAfterDelay(h http.Header, attempt int, now time.Time) time.Duration {
	if s := strings.TrimSpace(h.Get("Retry-After")); s != "" {
		if secs, err := strconv.Atoi(s); err == nil && secs > 0 {
			return min(time.Duration(secs)*time.Second, maxRetryDelay)
		}
		if t, err := http.ParseTime(s); err == nil {
			if d := t.Sub(now); d > 0 {
				return min(max(d, time.Second), maxRetryDelay)
			}
		}
	}
	for _, hdr := range []string{"X-RateLimit-Reset", "RateLimit-Reset"} {
		if s := strings.TrimSpace(h.Get(hdr)); s != "" {
			if v, err := strconv.ParseInt(s, 10, 64); err == nil && v > 0 {
				var d time.Duration
				if v > 1_000_000_000 {
					d = time.Unix(v, 0).Sub(now)
				} else {
					d = time.Duration(v) * time.Second
				}
				if d > 0 {
					return min(max(d, time.Second), maxRetryDelay)
				}
			}
		}
	}
	base := min(baseRetryDelay<<attempt, maxRetryDelay)
	// Add up to 25% jitter so concurrent callers do not retry in lockstep.
	jitter := time.Duration(rand.Int64N(int64(base/4) + 1))
	return min(base+jitter, maxRetryDelay)
}

func sleepRetry(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func normalizeVector(v []float32) []float32 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return v
	}
	inv := float32(1.0 / math.Sqrt(sum))
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = x * inv
	}
	return out
}
