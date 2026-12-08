package chatsearch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/openchats"
	"github.com/charmbracelet/crush/internal/projects"
)

const (
	queryPrefix       = "search_query: "
	documentPrefix    = "search_document: "
	queryEmbedTimeout = 5 * time.Second
	backfillPaceDelay = 300 * time.Millisecond
)

// Status reports background indexing state for the Settings page.
type Status struct {
	Running      bool   `json:"running"`
	Total        int    `json:"total"`
	Done         int    `json:"done"`
	Skipped      int    `json:"skipped"`
	Errors       int    `json:"errors"`
	IndexedChats int    `json:"indexed_chats"`
	LastError    string `json:"last_error,omitempty"`
}

// Service manages background chat indexing and hybrid search.
type Service struct {
	store    *Store
	embedder Embedder
	cfgFunc  func() *config.Config

	mu             sync.Mutex
	status         Status
	backfillCancel context.CancelFunc
	closed         bool
	inFlight       map[string]bool
}

// NewService opens the chat search index at dbPath (or DefaultDBPath if empty).
func NewService(dbPath string, cfgFunc func() *config.Config) (*Service, error) {
	if dbPath == "" {
		dbPath = DefaultDBPath()
	}
	store, err := Open(dbPath)
	if err != nil {
		return nil, err
	}
	return &Service{
		store:    store,
		embedder: NewTinfoilEmbedder(cfgFunc),
		cfgFunc:  cfgFunc,
		inFlight: make(map[string]bool),
	}, nil
}

// NewServiceWithEmbedder is a constructor for tests with a custom embedder.
func NewServiceWithEmbedder(store *Store, embedder Embedder, cfgFunc func() *config.Config) *Service {
	return &Service{
		store:    store,
		embedder: embedder,
		cfgFunc:  cfgFunc,
		inFlight: make(map[string]bool),
	}
}

// Close stops any running backfill and closes the index database.
func (s *Service) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.closed = true
	cancel := s.backfillCancel
	s.backfillCancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return s.store.Close()
}

// Enabled reports whether options.auto_embed_chats is turned on.
func (s *Service) Enabled() bool {
	if s == nil || s.cfgFunc == nil {
		return false
	}
	cfg := s.cfgFunc()
	return cfg != nil && cfg.Options != nil && cfg.Options.AutoEmbedChats
}

// Status returns the current indexing status and total indexed chat count.
func (s *Service) Status(ctx context.Context) Status {
	if s == nil {
		return Status{}
	}
	s.mu.Lock()
	st := s.status
	s.mu.Unlock()
	if n, err := s.store.CountIndexed(ctx); err == nil {
		st.IndexedChats = n
	}
	return st
}

// DeleteSession removes a deleted chat from the search index.
func (s *Service) DeleteSession(ctx context.Context, sessionID, dataDir string) error {
	if s == nil || sessionID == "" {
		return nil
	}
	if dataDir == "" {
		return s.store.DeleteBySessionID(ctx, sessionID)
	}
	return s.store.DeleteChat(ctx, sessionID, dataDir)
}

// PurgeSession removes a locked chat from the search index and compacts the
// database so plaintext does not remain in old pages or FTS segments.
func (s *Service) PurgeSession(ctx context.Context, sessionID string) error {
	if s == nil || sessionID == "" {
		return nil
	}
	return s.store.PurgeBySessionID(ctx, sessionID)
}

// RenameSession updates a chat's title in the search index.
func (s *Service) RenameSession(ctx context.Context, sessionID, dataDir, title string) error {
	if s == nil || sessionID == "" || dataDir == "" {
		return nil
	}
	return s.store.RenameChat(ctx, sessionID, dataDir, title)
}

// Search performs hybrid meaning + word search across indexed chats.
func (s *Service) Search(ctx context.Context, query, folder string, limit int) ([]Result, error) {
	if s == nil {
		return nil, nil
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}
	var queryVec []float32
	model := ""
	if s.embedder != nil {
		model = s.embedder.Model()
		qCtx, cancel := context.WithTimeout(ctx, queryEmbedTimeout)
		type embedOut struct {
			vecs [][]float32
			err  error
		}
		ch := make(chan embedOut, 1)
		go func() {
			vecs, err := s.embedder.Embed(qCtx, []string{queryPrefix + query})
			ch <- embedOut{vecs: vecs, err: err}
		}()
		select {
		case res := <-ch:
			cancel()
			if res.err != nil {
				if !errors.Is(res.err, ErrNoTinfoilKey) {
					slog.Warn("Chat search falling back to word search", "error", res.err)
				}
			} else if len(res.vecs) == 1 {
				queryVec = res.vecs[0]
			}
		case <-qCtx.Done():
			cancel()
			slog.Warn("Chat search timed out waiting for embeddings; falling back to word search")
		}
	}
	return s.store.Search(ctx, query, queryVec, model, folder, limit)
}

// IndexSessionAsync indexes one closed chat in the background if the setting is on.
func (s *Service) IndexSessionAsync(dir, dataDir, sessionID string) {
	if s == nil || !s.Enabled() || sessionID == "" || dataDir == "" {
		return
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		indexed, err := s.IndexSession(ctx, dir, dataDir, sessionID)
		if err != nil {
			if !errors.Is(err, ErrNoTinfoilKey) {
				slog.Warn("Failed to index closed chat", "session_id", sessionID, "error", err)
			}
			return
		}
		if indexed {
			s.mu.Lock()
			if !s.status.Running {
				s.status.LastError = ""
			}
			s.mu.Unlock()
		}
	}()
}

// IndexSession reads one chat from its project's crush.db and updates the
// search index if its content changed. Returns true if it embedded the chat.
func (s *Service) IndexSession(ctx context.Context, dir, dataDir, sessionID string) (bool, error) {
	if s == nil || sessionID == "" || dataDir == "" {
		return false, nil
	}
	dataDir = filepath.Clean(dataDir)
	dbPath := filepath.Join(dataDir, "crush.db")
	if _, err := os.Stat(dbPath); err != nil {
		return false, nil
	}
	con, err := openProjectDBReadOnly(dbPath)
	if err != nil {
		return false, err
	}
	defer con.Close()

	return s.indexSessionFromDB(ctx, con, dir, dataDir, sessionID)
}

func (s *Service) indexSessionFromDB(ctx context.Context, con *sql.DB, dir, dataDir, sessionID string) (bool, error) {
	key := filepath.Clean(dataDir) + "#" + sessionID
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false, nil
	}
	if s.inFlight[key] {
		s.mu.Unlock()
		return false, nil
	}
	s.inFlight[key] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.inFlight, key)
		s.mu.Unlock()
	}()

	var (
		title     string
		parentID  sql.NullString
		msgCount  int64
		updatedAt int64
		createdAt int64
		lockState sql.NullString
	)
	err := con.QueryRowContext(ctx,
		`SELECT title, parent_session_id, message_count, updated_at, created_at, lock_state FROM sessions WHERE id = ?`,
		sessionID,
	).Scan(&title, &parentID, &msgCount, &updatedAt, &createdAt, &lockState)
	if err == sql.ErrNoRows {
		_ = s.store.DeleteChat(ctx, sessionID, dataDir)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Never index sub-agent sessions, empty drafts, or locked chats.
	if (parentID.Valid && parentID.String != "") || msgCount == 0 || strings.TrimSpace(lockState.String) != "" {
		_ = s.store.DeleteChat(ctx, sessionID, dataDir)
		return false, nil
	}

	rows, err := con.QueryContext(ctx,
		`SELECT role, parts FROM messages WHERE session_id = ? ORDER BY created_at ASC`,
		sessionID,
	)
	if err != nil {
		return false, err
	}
	var msgs []MessageRecord
	for rows.Next() {
		var r MessageRecord
		if err := rows.Scan(&r.Role, &r.Parts); err != nil {
			_ = rows.Close()
			return false, err
		}
		msgs = append(msgs, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()

	text := ExtractChatText(msgs)
	if text == "" {
		_ = s.store.DeleteChat(ctx, sessionID, dataDir)
		return false, nil
	}
	hash := ContentHash(title, text)
	model := s.embedder.Model()
	needs, err := s.store.NeedsIndex(ctx, sessionID, dataDir, hash, model)
	if err != nil || !needs {
		return false, err
	}

	chunks := ChunkText(title, text, defaultChunkChars, defaultChunkOverlap)
	if len(chunks) == 0 {
		return false, nil
	}
	prefixed := make([]string, len(chunks))
	for i, ch := range chunks {
		prefixed[i] = documentPrefix + ch
	}
	vecs, err := s.embedder.Embed(ctx, prefixed)
	if err != nil {
		return false, err
	}
	if len(vecs) != len(chunks) {
		return false, fmt.Errorf("embedder returned %d vectors for %d chunks", len(vecs), len(chunks))
	}

	// Re-check lock state and existence after the network call so a chat
	// locked or deleted while embedding never reappears in the index.
	var afterLock sql.NullString
	var afterCount int64
	if err := con.QueryRowContext(ctx,
		`SELECT message_count, lock_state FROM sessions WHERE id = ?`,
		sessionID,
	).Scan(&afterCount, &afterLock); err == sql.ErrNoRows || (err == nil && (afterCount == 0 || strings.TrimSpace(afterLock.String) != "")) {
		_ = s.store.DeleteChat(ctx, sessionID, dataDir)
		return false, nil
	} else if err != nil {
		return false, err
	}

	cv := make([]ChunkVector, len(chunks))
	for i := range chunks {
		cv[i] = ChunkVector{Text: chunks[i], Embedding: vecs[i]}
	}
	if dir == "" {
		dir = filepath.Dir(dataDir)
	}
	err = s.store.UpsertChat(ctx, IndexedChat{
		SessionID:   sessionID,
		Directory:   dir,
		DataDir:     dataDir,
		Title:       title,
		UpdatedAt:   updatedAt,
		CreatedAt:   createdAt,
		ContentHash: hash,
		Model:       model,
	}, cv)
	return err == nil, err
}

// StartBackfill indexes all older closed chats across all registered projects
// in a single background worker. Calling it while already running is a no-op.
func (s *Service) StartBackfill() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed || s.status.Running {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.backfillCancel = cancel
	s.status = Status{Running: true}
	s.mu.Unlock()

	go s.runBackfill(ctx)
}

// StopBackfill cancels any running background backfill.
func (s *Service) StopBackfill() {
	if s == nil {
		return
	}
	s.mu.Lock()
	cancel := s.backfillCancel
	s.backfillCancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

type backfillTarget struct {
	dir       string
	dataDir   string
	sessionID string
}

func (s *Service) runBackfill(ctx context.Context) {
	defer func() {
		s.mu.Lock()
		s.status.Running = false
		s.backfillCancel = nil
		s.mu.Unlock()
	}()

	list, err := projects.Load()
	if err != nil {
		s.setBackfillError(err)
		return
	}

	openIDs := map[string]bool{}
	if oc, err := openchats.Open(); err == nil {
		for _, c := range oc.Chats() {
			if c.ID != "" {
				openIDs[c.ID] = true
			}
		}
	}

	seenDirs := map[string]bool{}
	var targets []backfillTarget
	for _, p := range list.Projects {
		if ctx.Err() != nil {
			return
		}
		dd := p.DataDir
		if dd == "" && p.Path != "" {
			dd = filepath.Join(p.Path, ".crush")
		}
		if dd == "" {
			continue
		}
		dd = filepath.Clean(dd)
		if seenDirs[dd] {
			continue
		}
		seenDirs[dd] = true

		dbPath := filepath.Join(dd, "crush.db")
		if _, err := os.Stat(dbPath); err != nil {
			continue
		}
		con, err := openProjectDBReadOnly(dbPath)
		if err != nil {
			continue
		}
		rows, err := con.QueryContext(ctx, `
			SELECT id FROM sessions
			WHERE parent_session_id IS NULL
			  AND message_count > 0
			  AND (lock_state IS NULL OR lock_state = '')
			ORDER BY updated_at DESC
		`)
		if err == nil {
			for rows.Next() {
				var sid string
				if rows.Scan(&sid) == nil && sid != "" && !openIDs[sid] {
					targets = append(targets, backfillTarget{dir: p.Path, dataDir: dd, sessionID: sid})
				}
			}
			_ = rows.Close()
		}
		_ = con.Close()
	}

	s.mu.Lock()
	s.status.Total = len(targets)
	s.mu.Unlock()

	var currentDir string
	var con *sql.DB
	defer func() {
		if con != nil {
			_ = con.Close()
		}
	}()

	var (
		paceDelay    time.Duration
		prevCooldown int
		tinfoilEmb   *TinfoilEmbedder
	)
	if te, ok := s.embedder.(*TinfoilEmbedder); ok {
		tinfoilEmb = te
		prevCooldown = te.CooldownHits()
	}

	for _, t := range targets {
		if ctx.Err() != nil || !s.Enabled() {
			return
		}
		if t.dataDir != currentDir {
			if con != nil {
				_ = con.Close()
				con = nil
			}
			c, err := openProjectDBReadOnly(filepath.Join(t.dataDir, "crush.db"))
			if err != nil {
				s.recordBackfillStep(false, err)
				continue
			}
			con = c
			currentDir = t.dataDir
		}
		embedded, err := s.indexSessionFromDB(ctx, con, t.dir, t.dataDir, t.sessionID)
		if errors.Is(err, ErrNoTinfoilKey) || errors.Is(err, ErrTinfoilQuota) {
			s.setBackfillError(err)
			return
		}
		s.recordBackfillStep(embedded, err)
		if tinfoilEmb != nil {
			if hits := tinfoilEmb.CooldownHits(); hits > prevCooldown {
				prevCooldown = hits
				paceDelay = backfillPaceDelay
			}
		}
		if embedded && paceDelay > 0 && !sleepRetry(ctx, paceDelay) {
			return
		}
	}
}

func (s *Service) recordBackfillStep(embedded bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.status.Errors++
		s.status.LastError = err.Error()
		return
	}
	if embedded {
		s.status.Done++
		s.status.LastError = ""
	} else {
		s.status.Skipped++
	}
}

func (s *Service) setBackfillError(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	s.status.Errors++
	s.status.LastError = err.Error()
	s.mu.Unlock()
}

func openProjectDBReadOnly(dbPath string) (*sql.DB, error) {
	dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(3000)", dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}
