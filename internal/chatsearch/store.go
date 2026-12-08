package chatsearch

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/charmbracelet/crush/internal/config"
	_ "modernc.org/sqlite"
)

const (
	dbFileName   = "chat-search.db"
	rrfK         = 60.0
	defaultLimit = 50
)

// IndexedChat holds metadata for one indexed chat session.
type IndexedChat struct {
	SessionID   string
	Directory   string
	DataDir     string
	Title       string
	UpdatedAt   int64
	CreatedAt   int64
	ContentHash string
	Model       string
}

// ChunkVector holds one text chunk and its unit-normalized embedding.
type ChunkVector struct {
	Text      string
	Embedding []float32
}

// Result is one hybrid search hit returned to callers.
type Result struct {
	SessionID string  `json:"id"`
	Directory string  `json:"directory"`
	DataDir   string  `json:"data_dir"`
	Title     string  `json:"title"`
	UpdatedAt int64   `json:"updated_at"`
	CreatedAt int64   `json:"created_at"`
	Score     float64 `json:"score"`
}

// Store persists chat chunks, FTS5 word index, and embedding vectors in SQLite.
type Store struct {
	db *sql.DB
}

// DefaultDBPath returns ~/.local/share/crush/chat-search.db.
func DefaultDBPath() string {
	return filepath.Join(filepath.Dir(config.GlobalConfigData()), dbFileName)
}

// Open opens or creates the chat search SQLite database at path.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("creating chat search dir: %w", err)
	}
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=secure_delete(ON)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening chat search db: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := initSchema(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// Close closes the underlying SQLite database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func initSchema(db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS chats (
			session_id TEXT NOT NULL,
			directory TEXT NOT NULL,
			data_dir TEXT NOT NULL,
			title TEXT NOT NULL,
			updated_at INTEGER NOT NULL,
			created_at INTEGER NOT NULL,
			content_hash TEXT NOT NULL,
			model TEXT NOT NULL,
			chunk_count INTEGER NOT NULL DEFAULT 0,
			indexed_at INTEGER NOT NULL,
			PRIMARY KEY (session_id, data_dir)
		);`,
		`CREATE TABLE IF NOT EXISTS chunks (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			data_dir TEXT NOT NULL,
			chunk_index INTEGER NOT NULL,
			text TEXT NOT NULL,
			embedding BLOB,
			FOREIGN KEY (session_id, data_dir) REFERENCES chats(session_id, data_dir) ON DELETE CASCADE
		);`,
		`CREATE INDEX IF NOT EXISTS idx_chunks_session ON chunks (session_id, data_dir);`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS chunks_fts USING fts5(
			session_id UNINDEXED,
			data_dir UNINDEXED,
			title,
			text,
			tokenize='unicode61'
		);`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("initializing chat search schema: %w", err)
		}
	}
	return nil
}

// NeedsIndex reports whether the chat is missing or has a different hash/model.
func (s *Store) NeedsIndex(ctx context.Context, sessionID, dataDir, contentHash, model string) (bool, error) {
	dataDir = filepath.Clean(dataDir)
	var savedHash, savedModel string
	err := s.db.QueryRowContext(ctx,
		`SELECT content_hash, model FROM chats WHERE session_id = ? AND data_dir = ?`,
		sessionID, dataDir,
	).Scan(&savedHash, &savedModel)
	if err == sql.ErrNoRows {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return savedHash != contentHash || savedModel != model, nil
}

// UpsertChat atomically replaces a chat's indexed chunks, vectors, and FTS rows.
func (s *Store) UpsertChat(ctx context.Context, chat IndexedChat, chunks []ChunkVector) error {
	chat.DataDir = filepath.Clean(chat.DataDir)
	chat.Directory = filepath.Clean(chat.Directory)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM chunks_fts WHERE session_id = ? AND data_dir = ?`, chat.SessionID, chat.DataDir); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chunks WHERE session_id = ? AND data_dir = ?`, chat.SessionID, chat.DataDir); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO chats (session_id, directory, data_dir, title, updated_at, created_at, content_hash, model, chunk_count, indexed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id, data_dir) DO UPDATE SET
			directory = excluded.directory,
			title = excluded.title,
			updated_at = excluded.updated_at,
			created_at = excluded.created_at,
			content_hash = excluded.content_hash,
			model = excluded.model,
			chunk_count = excluded.chunk_count,
			indexed_at = excluded.indexed_at
	`, chat.SessionID, chat.Directory, chat.DataDir, chat.Title, chat.UpdatedAt, chat.CreatedAt, chat.ContentHash, chat.Model, len(chunks), time.Now().Unix()); err != nil {
		return err
	}

	chunkStmt, err := tx.PrepareContext(ctx, `INSERT INTO chunks (session_id, data_dir, chunk_index, text, embedding) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer chunkStmt.Close()

	ftsStmt, err := tx.PrepareContext(ctx, `INSERT INTO chunks_fts (session_id, data_dir, title, text) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer ftsStmt.Close()

	for i, ch := range chunks {
		blob := encodeFloat32s(ch.Embedding)
		if _, err := chunkStmt.ExecContext(ctx, chat.SessionID, chat.DataDir, i, ch.Text, blob); err != nil {
			return err
		}
		if _, err := ftsStmt.ExecContext(ctx, chat.SessionID, chat.DataDir, chat.Title, ch.Text); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteChat removes one chat from the search index.
func (s *Store) DeleteChat(ctx context.Context, sessionID, dataDir string) error {
	dataDir = filepath.Clean(dataDir)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM chunks_fts WHERE session_id = ? AND data_dir = ?`, sessionID, dataDir); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chats WHERE session_id = ? AND data_dir = ?`, sessionID, dataDir); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteBySessionID removes any indexed chat with sessionID across all folders.
func (s *Store) DeleteBySessionID(ctx context.Context, sessionID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM chunks_fts WHERE session_id = ?`, sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chats WHERE session_id = ?`, sessionID); err != nil {
		return err
	}
	return tx.Commit()
}

// PurgeBySessionID removes any indexed chat with sessionID and rewrites
// FTS5/WAL/free pages so locked chat plaintext does not linger on disk.
func (s *Store) PurgeBySessionID(ctx context.Context, sessionID string) error {
	if err := s.DeleteBySessionID(ctx, sessionID); err != nil {
		return err
	}
	_, _ = s.db.ExecContext(ctx, `INSERT INTO chunks_fts(chunks_fts) VALUES('optimize')`)
	_, _ = s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	_, _ = s.db.ExecContext(ctx, `VACUUM`)
	return nil
}

// RenameChat updates a chat's title in both chats and chunks_fts.
func (s *Store) RenameChat(ctx context.Context, sessionID, dataDir, title string) error {
	dataDir = filepath.Clean(dataDir)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE chats SET title = ? WHERE session_id = ? AND data_dir = ?`, title, sessionID, dataDir); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chunks_fts SET title = ? WHERE session_id = ? AND data_dir = ?`, title, sessionID, dataDir); err != nil {
		return err
	}
	return tx.Commit()
}

// CountIndexed returns the number of chats currently stored in the index.
func (s *Store) CountIndexed(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chats`).Scan(&n)
	return n, err
}

type chatKey struct {
	sessionID string
	dataDir   string
}

type chatMeta struct {
	sessionID string
	directory string
	dataDir   string
	title     string
	updatedAt int64
	createdAt int64
}

// Search runs hybrid FTS5 word search + cosine vector search blended with
// reciprocal rank fusion. If queryVec is nil, it runs word search only.
func (s *Store) Search(ctx context.Context, query string, queryVec []float32, model, folder string, limit int) ([]Result, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = defaultLimit
	}
	cleanFolder := ""
	if strings.TrimSpace(folder) != "" {
		cleanFolder = filepath.Clean(folder)
	}

	// 1. Word search via FTS5 (no GROUP BY so bm25() stays valid; dedup by chat in Go).
	ftsRanks := map[chatKey]int{}
	if ftsQuery := buildFTSQuery(query); ftsQuery != "" {
		var (
			rows *sql.Rows
			err  error
		)
		rowLimit := limit * 10
		if cleanFolder != "" {
			rows, err = s.db.QueryContext(ctx, `
				SELECT f.session_id, f.data_dir, bm25(chunks_fts, 0.0, 0.0, 2.0, 1.0) AS rank_score
				FROM chunks_fts f
				JOIN chats c ON c.session_id = f.session_id AND c.data_dir = f.data_dir
				WHERE chunks_fts MATCH ? AND c.directory = ?
				ORDER BY rank_score ASC
				LIMIT ?
			`, ftsQuery, cleanFolder, rowLimit)
		} else {
			rows, err = s.db.QueryContext(ctx, `
				SELECT session_id, data_dir, bm25(chunks_fts, 0.0, 0.0, 2.0, 1.0) AS rank_score
				FROM chunks_fts
				WHERE chunks_fts MATCH ?
				ORDER BY rank_score ASC
				LIMIT ?
			`, ftsQuery, rowLimit)
		}
		if err != nil {
			return nil, fmt.Errorf("fts chat search: %w", err)
		}
		rank := 1
		for rows.Next() {
			var sid, ddir string
			var score float64
			if err := rows.Scan(&sid, &ddir, &score); err != nil {
				_ = rows.Close()
				return nil, err
			}
			k := chatKey{sessionID: sid, dataDir: ddir}
			if _, seen := ftsRanks[k]; seen {
				continue
			}
			ftsRanks[k] = rank
			rank++
			if len(ftsRanks) >= limit*3 {
				break
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}

	// 2. Meaning search via cosine similarity on unit-normalized chunk vectors.
	vecRanks := map[chatKey]int{}
	vecScores := map[chatKey]float64{}
	if len(queryVec) > 0 {
		var (
			rows *sql.Rows
			err  error
		)
		if cleanFolder != "" {
			rows, err = s.db.QueryContext(ctx, `
				SELECT ch.session_id, ch.data_dir, ch.embedding
				FROM chunks ch
				JOIN chats c ON c.session_id = ch.session_id AND c.data_dir = ch.data_dir
				WHERE ch.embedding IS NOT NULL AND c.directory = ? AND (? = '' OR c.model = ?)
			`, cleanFolder, model, model)
		} else {
			rows, err = s.db.QueryContext(ctx, `
				SELECT ch.session_id, ch.data_dir, ch.embedding
				FROM chunks ch
				JOIN chats c ON c.session_id = ch.session_id AND c.data_dir = ch.data_dir
				WHERE ch.embedding IS NOT NULL AND (? = '' OR c.model = ?)
			`, model, model)
		}
		if err != nil {
			return nil, err
		}
		bestByChat := map[chatKey]float64{}
		for rows.Next() {
			var sid, ddir string
			var blob []byte
			if err := rows.Scan(&sid, &ddir, &blob); err != nil {
				_ = rows.Close()
				return nil, err
			}
			sim := dotProductBlob(queryVec, blob)
			if sim <= 0 {
				continue
			}
			k := chatKey{sessionID: sid, dataDir: ddir}
			if prev, ok := bestByChat[k]; !ok || sim > prev {
				bestByChat[k] = sim
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()

		type scoredKey struct {
			key   chatKey
			score float64
		}
		list := make([]scoredKey, 0, len(bestByChat))
		for k, sc := range bestByChat {
			// Skip very weak semantic matches when there is no word match.
			if sc < 0.25 {
				continue
			}
			list = append(list, scoredKey{key: k, score: sc})
		}
		slices.SortFunc(list, func(a, b scoredKey) int {
			return cmp.Compare(b.score, a.score)
		})
		for i, item := range list {
			if i >= limit*3 {
				break
			}
			vecRanks[item.key] = i + 1
			vecScores[item.key] = item.score
		}
	}

	// 3. Merge via Reciprocal Rank Fusion.
	scores := map[chatKey]float64{}
	for k, r := range ftsRanks {
		scores[k] += 1.0 / (rrfK + float64(r))
	}
	for k, r := range vecRanks {
		scores[k] += 1.0 / (rrfK + float64(r))
	}
	if len(scores) == 0 {
		return nil, nil
	}

	// Fetch metadata for candidate chats.
	results := make([]Result, 0, len(scores))
	lowerQ := strings.ToLower(query)
	for k, rrf := range scores {
		var m chatMeta
		err := s.db.QueryRowContext(ctx,
			`SELECT session_id, directory, data_dir, title, updated_at, created_at FROM chats WHERE session_id = ? AND data_dir = ?`,
			k.sessionID, k.dataDir,
		).Scan(&m.sessionID, &m.directory, &m.dataDir, &m.title, &m.updatedAt, &m.createdAt)
		if err != nil {
			continue
		}
		score := rrf
		if strings.Contains(strings.ToLower(m.title), lowerQ) {
			score += 0.01
		}
		// Tie-break slightly by raw vector similarity if present.
		if vs, ok := vecScores[k]; ok {
			score += vs * 0.001
		}
		results = append(results, Result{
			SessionID: m.sessionID,
			Directory: m.directory,
			DataDir:   m.dataDir,
			Title:     m.title,
			UpdatedAt: m.updatedAt,
			CreatedAt: m.createdAt,
			Score:     score,
		})
	}

	slices.SortFunc(results, func(a, b Result) int {
		if c := cmp.Compare(b.Score, a.Score); c != 0 {
			return c
		}
		return cmp.Compare(b.UpdatedAt, a.UpdatedAt)
	})
	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

// buildFTSQuery turns a free-form user query into a safe FTS5 query using
// quoted prefix terms joined by OR so punctuation never breaks FTS5 parsing.
func buildFTSQuery(query string) string {
	var tokens []string
	var cur strings.Builder
	for _, r := range query {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			cur.WriteRune(r)
		} else if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	if cur.Len() > 0 {
		tokens = append(tokens, cur.String())
	}
	if len(tokens) == 0 {
		return ""
	}
	parts := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		parts = append(parts, `"`+tok+`"*`)
	}
	return strings.Join(parts, " OR ")
}

func encodeFloat32s(v []float32) []byte {
	if len(v) == 0 {
		return nil
	}
	b := make([]byte, len(v)*4)
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(x))
	}
	return b
}

func dotProductBlob(a []float32, blob []byte) float64 {
	if len(a) == 0 || len(blob) != len(a)*4 {
		return 0
	}
	var sum float64
	for i, x := range a {
		y := math.Float32frombits(binary.LittleEndian.Uint32(blob[i*4:]))
		sum += float64(x) * float64(y)
	}
	return sum
}
