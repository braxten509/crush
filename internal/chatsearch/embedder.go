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
	"net/http"
	"strconv"
	"strings"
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
	maxEmbedRetries     = 3
	embedRequestTimeout = 30 * time.Second
)

// ErrNoTinfoilKey reports that no enabled Tinfoil account with an API key is configured.
var ErrNoTinfoilKey = errors.New("no Tinfoil API key configured")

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
	} `json:"error,omitempty"`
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
			if !sleepRetry(ctx, time.Duration(attempt+1)*time.Second) {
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

		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("tinfoil embeddings HTTP %d", resp.StatusCode)
			wait := retryAfterDelay(resp.Header, attempt)
			if !sleepRetry(ctx, wait) {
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

func retryAfterDelay(h http.Header, attempt int) time.Duration {
	if s := h.Get("Retry-After"); s != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && secs > 0 {
			return min(time.Duration(secs)*time.Second, 15*time.Second)
		}
	}
	return time.Duration(1<<attempt) * time.Second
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
