package chatsearch

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/csync"
	"github.com/stretchr/testify/require"
)

type fakeEmbedder struct {
	model string
	calls atomic.Int32
	fn    func(text string) []float32
}

func (f *fakeEmbedder) Model() string { return f.model }

func (f *fakeEmbedder) Embed(_ context.Context, inputs []string) ([][]float32, error) {
	f.calls.Add(1)
	out := make([][]float32, len(inputs))
	for i, s := range inputs {
		out[i] = normalizeVector(f.fn(s))
	}
	return out, nil
}

func setupProjectDB(t *testing.T) (dir, dataDir string, db *sql.DB) {
	t.Helper()
	dir = t.TempDir()
	dataDir = filepath.Join(dir, ".crush")
	require.NoError(t, osMkdirAll(dataDir))
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "crush.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			parent_session_id TEXT,
			title TEXT NOT NULL,
			message_count INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL,
			created_at INTEGER NOT NULL,
			lock_state TEXT NOT NULL DEFAULT ''
		);
		CREATE TABLE messages (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			role TEXT NOT NULL,
			parts TEXT NOT NULL,
			created_at INTEGER NOT NULL
		);
	`)
	require.NoError(t, err)
	return dir, dataDir, db
}

func osMkdirAll(dir string) error {
	store, err := Open(filepath.Join(dir, "tmp-init.db"))
	if err != nil {
		return err
	}
	return store.Close()
}

func TestIndexUpdatesOnNewMessagesAndSkipsLocked(t *testing.T) {
	t.Parallel()
	dir, dataDir, projDB := setupProjectDB(t)
	store, err := Open(filepath.Join(t.TempDir(), "chat-search.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	emb := &fakeEmbedder{
		model: DefaultModel,
		fn:    func(string) []float32 { return []float32{1, 0, 0} },
	}
	svc := NewServiceWithEmbedder(store, emb, nil)

	_, err = projDB.Exec(`INSERT INTO sessions (id, title, message_count, updated_at, created_at) VALUES ('s1', 'Project setup', 1, 100, 100)`)
	require.NoError(t, err)
	_, err = projDB.Exec(`INSERT INTO messages (id, session_id, role, parts, created_at) VALUES ('m1', 's1', 'user', '[{"type":"text","data":{"text":"build a logger for our app"}}]', 100)`)
	require.NoError(t, err)

	// First index embeds the chat.
	indexed, err := svc.IndexSession(t.Context(), dir, dataDir, "s1")
	require.NoError(t, err)
	require.True(t, indexed)
	require.Equal(t, int32(1), emb.calls.Load())

	// Second index with unchanged content skips embedding.
	indexed, err = svc.IndexSession(t.Context(), dir, dataDir, "s1")
	require.NoError(t, err)
	require.False(t, indexed)
	require.Equal(t, int32(1), emb.calls.Load())

	// Adding a new message triggers a re-index.
	_, err = projDB.Exec(`UPDATE sessions SET message_count = 2, updated_at = 200 WHERE id = 's1'`)
	require.NoError(t, err)
	_, err = projDB.Exec(`INSERT INTO messages (id, session_id, role, parts, created_at) VALUES ('m2', 's1', 'assistant', '[{"type":"text","data":{"text":"added rotating file logs"}}]', 200)`)
	require.NoError(t, err)

	indexed, err = svc.IndexSession(t.Context(), dir, dataDir, "s1")
	require.NoError(t, err)
	require.True(t, indexed)
	require.Equal(t, int32(2), emb.calls.Load())

	// Locking the chat removes it from the index.
	_, err = projDB.Exec(`UPDATE sessions SET lock_state = 'locked' WHERE id = 's1'`)
	require.NoError(t, err)
	indexed, err = svc.IndexSession(t.Context(), dir, dataDir, "s1")
	require.NoError(t, err)
	require.False(t, indexed)
	n, err := store.CountIndexed(t.Context())
	require.NoError(t, err)
	require.Equal(t, 0, n)
}

func TestHybridSearchBlendsWordAndMeaning(t *testing.T) {
	t.Parallel()
	store, err := Open(filepath.Join(t.TempDir(), "chat-search.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Chat A matches semantically (axis 0 = telemetry/logging); Chat B matches a literal word (axis 1 = cooking).
	require.NoError(t, store.UpsertChat(t.Context(), IndexedChat{
		SessionID: "chat-logs", Directory: "/proj/a", DataDir: "/proj/a/.crush",
		Title: "Backend cleanup", UpdatedAt: 200, CreatedAt: 100, ContentHash: "h1", Model: DefaultModel,
	}, []ChunkVector{
		{Text: "configured structured audit trail and rotated output files", Embedding: normalizeVector([]float32{1, 0, 0})},
	}))
	require.NoError(t, store.UpsertChat(t.Context(), IndexedChat{
		SessionID: "chat-food", Directory: "/proj/b", DataDir: "/proj/b/.crush",
		Title: "Dinner ideas", UpdatedAt: 300, CreatedAt: 100, ContentHash: "h2", Model: DefaultModel,
	}, []ChunkVector{
		{Text: "roasted vegetables and pasta recipe", Embedding: normalizeVector([]float32{0, 1, 0})},
	}))

	// Semantic-only query ("making logs") has no exact word match in chat-logs,
	// yet its vector aligns with chat-logs and finds it first.
	hits, err := store.Search(t.Context(), "making logs", normalizeVector([]float32{0.98, 0.05, 0}), DefaultModel, "", 10)
	require.NoError(t, err)
	require.NotEmpty(t, hits)
	require.Equal(t, "chat-logs", hits[0].SessionID)

	// Word-only fallback (nil queryVec) still finds literal matches via FTS5.
	wordHits, err := store.Search(t.Context(), "pasta", nil, DefaultModel, "", 10)
	require.NoError(t, err)
	require.Len(t, wordHits, 1)
	require.Equal(t, "chat-food", wordHits[0].SessionID)
}

func TestTinfoilEmbedderRejectsMalformedResponses(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/embeddings", r.URL.Path)
		require.True(t, strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "))
		var req embedRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		if len(req.Input) == 2 && req.Input[0] == "dup" {
			// Duplicate index 0, missing index 1.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"index": 0, "embedding": []float32{3, 4}},
					{"index": 0, "embedding": []float32{3, 4}},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"index": 0, "embedding": []float32{3, 4}},
			},
		})
	}))
	t.Cleanup(srv.Close)

	providersMap := csync.NewMap[string, config.ProviderConfig]()
	providersMap.Set("tinfoil-2", config.ProviderConfig{
		ID:      "tinfoil-2",
		BaseURL: srv.URL,
		APIKey:  "test-key",
	})
	cfg := &config.Config{Providers: providersMap}

	emb := &TinfoilEmbedder{
		model:      DefaultModel,
		cfgFunc:    func() *config.Config { return cfg },
		httpClient: func(string) (*http.Client, error) { return srv.Client(), nil },
	}

	vecs, err := emb.Embed(t.Context(), []string{"ok"})
	require.NoError(t, err)
	require.Len(t, vecs, 1)
	require.InDelta(t, 0.6, vecs[0][0], 1e-5)
	require.InDelta(t, 0.8, vecs[0][1], 1e-5)

	_, err = emb.Embed(t.Context(), []string{"dup", "second"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "duplicate index")
}

func TestTinfoilEmbedderRetries429AndHonorsCooldown(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"index": 0, "embedding": []float32{3, 4}},
			},
		})
	}))
	t.Cleanup(srv.Close)

	providersMap := csync.NewMap[string, config.ProviderConfig]()
	providersMap.Set("tinfoil-2", config.ProviderConfig{
		ID:      "tinfoil-2",
		BaseURL: srv.URL,
		APIKey:  "test-key",
	})
	cfg := &config.Config{Providers: providersMap}

	now := time.Now().Truncate(time.Second)
	var sleeps []time.Duration
	emb := &TinfoilEmbedder{
		model:      DefaultModel,
		cfgFunc:    func() *config.Config { return cfg },
		httpClient: func(string) (*http.Client, error) { return srv.Client(), nil },
		nowFn:      func() time.Time { return now },
		sleepFn: func(_ context.Context, d time.Duration) bool {
			sleeps = append(sleeps, d)
			now = now.Add(d)
			return true
		},
	}

	vecs, err := emb.Embed(t.Context(), []string{"hello"})
	require.NoError(t, err)
	require.Len(t, vecs, 1)
	require.Equal(t, int32(2), hits.Load())
	require.Equal(t, []time.Duration{30 * time.Second}, sleeps)
	require.Equal(t, 1, emb.CooldownHits())

	// A caller whose deadline is shorter than an active cooldown fails fast
	// without hitting the server.
	emb.noteRateLimit(30 * time.Second)
	shortCtx, cancel := context.WithDeadline(t.Context(), now.Add(5*time.Second))
	defer cancel()
	_, err = emb.Embed(shortCtx, []string{"search query"})
	require.ErrorIs(t, err, ErrRateLimited)
	require.Equal(t, int32(2), hits.Load())
}

func TestTinfoilEmbedderStopsImmediatelyOnQuota429(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"code":"insufficient_quota","message":"key spending limit reached"}}`))
	}))
	t.Cleanup(srv.Close)

	providersMap := csync.NewMap[string, config.ProviderConfig]()
	providersMap.Set("tinfoil-2", config.ProviderConfig{
		ID:      "tinfoil-2",
		BaseURL: srv.URL,
		APIKey:  "test-key",
	})
	cfg := &config.Config{Providers: providersMap}

	var sleeps int
	emb := &TinfoilEmbedder{
		model:      DefaultModel,
		cfgFunc:    func() *config.Config { return cfg },
		httpClient: func(string) (*http.Client, error) { return srv.Client(), nil },
		sleepFn: func(context.Context, time.Duration) bool {
			sleeps++
			return true
		},
	}

	_, err := emb.Embed(t.Context(), []string{"hello"})
	require.ErrorIs(t, err, ErrTinfoilQuota)
	require.Equal(t, int32(1), hits.Load())
	require.Equal(t, 0, sleeps)
}
