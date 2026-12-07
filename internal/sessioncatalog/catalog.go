package sessioncatalog

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/crush/internal/db"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/projects"
	"github.com/charmbracelet/crush/internal/session"
)

// Catalog uses the registered project locations, never a scan of the home folder.
type Catalog struct {
	Directory, DataDirectory string
	// Shown lists chats an app shows right now. Listing never discards
	// them, even when they are old empty drafts. Listing only ever
	// discards drafts in DataDirectory's own database.
	Shown []string
	// Folders, when above 0, also lists the chats of that many most
	// recently used saved projects (the desktop's Recent, owner
	// 2026-10-20); the terminal's own list stays this workspace's.
	Folders int
	// Folder, when set, lists only that project's chats (the desktop's
	// folder "+" menu Open Chat, owner 2026-11-09); it wins over Folders.
	Folder string
}

// only is the one location whose folder is dir: the current workspace or a
// saved project; none when dir is neither.
func (c Catalog) only(dir string) ([]projects.Project, error) {
	want := catalogPath(dir)
	if catalogPath(c.Directory) == want {
		return []projects.Project{{Path: c.Directory, DataDir: c.DataDirectory}}, nil
	}
	known, err := projects.List()
	if err != nil {
		return nil, err
	}
	for _, project := range known {
		if project.DataDir != "" && catalogPath(project.Path) == want {
			return []projects.Project{project}, nil
		}
	}
	return nil, nil
}

// recent is the current workspace, then the n most recently used saved
// projects with a data directory.
func (c Catalog) recent(n int) ([]projects.Project, error) {
	known, err := projects.List()
	if err != nil {
		return nil, err
	}
	known = slices.Clone(known)
	slices.SortStableFunc(known, func(a, b projects.Project) int { return b.LastAccessed.Compare(a.LastAccessed) })
	result := []projects.Project{{Path: c.Directory, DataDir: c.DataDirectory}}
	for _, project := range known {
		if len(result) > n {
			break
		}
		if project.DataDir != "" {
			result = append(result, project)
		}
	}
	return result, nil
}

func (c Catalog) locations() ([]projects.Project, error) {
	known, err := projects.List()
	if err != nil {
		return nil, err
	}
	return append([]projects.Project{{Path: c.Directory, DataDir: c.DataDirectory}}, known...), nil
}

func catalogPath(path string) string {
	full, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	if real, err := filepath.EvalSymlinks(full); err == nil {
		return real
	}
	return full
}

// List returns the current workspace's chats (with Folders, also the recently
// used projects' chats), omitting drafts with no
// user message. Old abandoned drafts are discarded;
// the selected chat and recently created drafts are protected while a first
// message may be in flight. The DELETE rechecks message existence atomically.
func (c Catalog) List(ctx context.Context, selected string) ([]session.Session, error) {
	locations := []projects.Project{{Path: c.Directory, DataDir: c.DataDirectory}}
	if c.Folder != "" {
		var err error
		if locations, err = c.only(c.Folder); err != nil {
			return nil, err
		}
	} else if c.Folders > 0 {
		var err error
		if locations, err = c.recent(c.Folders); err != nil {
			return nil, err
		}
	}
	own := catalogPath(c.DataDirectory)
	result := []session.Session{}
	seen := map[string]bool{}
	for _, project := range locations {
		if project.DataDir == "" {
			continue
		}
		data := catalogPath(project.DataDir)
		if seen[data] {
			continue
		}
		seen[data] = true
		if _, err := os.Stat(filepath.Join(data, "crush.db")); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return nil, err
		}
		entries, err := catalogProject(ctx, project.Path, data, selected, c.Shown, data == own)
		if err != nil {
			if data != own {
				// Another folder's unreadable database never hides this one's chats.
				slog.Warn("Could not read another folder's saved chats", "directory", project.Path, "error", err)
				continue
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("read saved chats in %s: %w", project.Path, err)
		}
		result = append(result, entries...)
	}
	slices.SortStableFunc(result, func(a, b session.Session) int {
		if a.UpdatedAt > b.UpdatedAt {
			return -1
		}
		if a.UpdatedAt < b.UpdatedAt {
			return 1
		}
		return 0
	})
	return result, nil
}

var (
	discardMu       sync.Mutex
	lastDiscardByDB = map[string]time.Time{}
)

const discardCooldown = time.Minute

func shouldDiscard(data string) bool {
	discardMu.Lock()
	defer discardMu.Unlock()
	now := time.Now()
	if last, ok := lastDiscardByDB[data]; ok && now.Sub(last) < discardCooldown {
		return false
	}
	lastDiscardByDB[data] = now
	return true
}

func catalogProject(ctx context.Context, directory, data, selected string, shown []string, discard bool) ([]session.Session, error) {
	if !discard {
		if entries, err := queryCatalogReadOnly(ctx, directory, data); err == nil {
			return entries, nil
		}
	}
	conn, err := db.Connect(ctx, data)
	if err != nil {
		return nil, err
	}
	defer db.Release(data)
	if discard && shouldDiscard(data) {
		if err := discardEmptyBefore(ctx, conn, time.Now().Add(-5*time.Minute).Unix(), selected, shown...); err != nil {
			slog.Warn("Could not discard abandoned empty chats", "directory", directory, "error", err)
		}
	}
	return queryCatalog(ctx, conn, directory, data)
}

func queryCatalogReadOnly(ctx context.Context, directory, data string) ([]session.Session, error) {
	conn, err := db.ConnectReadOnly(ctx, filepath.Join(data, "crush.db"))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return queryCatalog(ctx, conn, directory, data)
}

func queryCatalog(ctx context.Context, conn *sql.DB, directory, data string) ([]session.Session, error) {
	// A locked chat has no messages here (they are in the vault) and is
	// listed all the same, with its lock (owner, 2026-11-03).
	// BranchOf: the chat a branch was made from (its origin link).
	rows, err := conn.QueryContext(ctx, `SELECT s.id, s.title, s.message_count, s.created_at, s.updated_at, s.lock_state,
 coalesce((SELECT b.parent_session_id FROM chat_branches b WHERE b.session_id=s.id AND coalesce(b.copied_from,'')='' LIMIT 1),'')
 FROM sessions s WHERE s.parent_session_id IS NULL
 AND (s.lock_state != '' OR EXISTS (SELECT 1 FROM messages m WHERE m.session_id=s.id AND m.role='user'))
 ORDER BY s.updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []session.Session{}
	for rows.Next() {
		s := session.Session{Directory: directory, DataDirectory: data}
		if err := rows.Scan(&s.ID, &s.Title, &s.MessageCount, &s.CreatedAt, &s.UpdatedAt, &s.LockState, &s.BranchOf); err != nil {
			return nil, err
		}
		result = append(result, s)
	}
	return result, rows.Err()
}

func discardEmptyBefore(ctx context.Context, conn *sql.DB, before int64, selected string, shown ...string) error {
	args := []any{selected, before}
	keep := ""
	if len(shown) > 0 {
		keep = " AND id NOT IN (?" + strings.Repeat(",?", len(shown)-1) + ")"
		for _, id := range shown {
			args = append(args, id)
		}
	}
	// A locked chat has no messages here and is never an empty draft.
	_, err := conn.ExecContext(ctx, `DELETE FROM sessions WHERE parent_session_id IS NULL
 AND id != ? AND created_at < ?`+keep+` AND lock_state = ''

 AND NOT EXISTS (SELECT 1 FROM messages WHERE session_id=sessions.id AND role='user')
 AND NOT EXISTS (SELECT 1 FROM messages WHERE session_id=sessions.id AND role='assistant' AND finished_at IS NULL)
 AND NOT EXISTS (SELECT 1 FROM sessions child WHERE child.parent_session_id=sessions.id)`, args...)
	return err
}

// Change validates the source against the registry so a client cannot supply
// an arbitrary database path. Renaming changes only the title, not usage data.
func (c Catalog) Change(ctx context.Context, target session.Session, remove bool) error {
	locations, err := c.locations()
	if err != nil {
		return err
	}
	for _, project := range locations {
		if project.DataDir == "" || catalogPath(project.DataDir) != catalogPath(target.DataDirectory) || catalogPath(project.Path) != catalogPath(target.Directory) {
			continue
		}
		if _, err := os.Stat(filepath.Join(project.DataDir, "crush.db")); err != nil {
			return err
		}
		conn, err := db.Connect(ctx, project.DataDir)
		if err != nil {
			return err
		}
		defer db.Release(project.DataDir)
		if !remove {
			_, err = conn.ExecContext(ctx, "UPDATE sessions SET title=? WHERE id=?", target.Title, target.ID)
			return err
		}
		// Do not delete a conversation currently streaming in another window.
		var unfinished bool
		if err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM messages WHERE session_id=? AND role='assistant' AND finished_at IS NULL)", target.ID).Scan(&unfinished); err != nil {
			return err
		}
		if unfinished {
			return fmt.Errorf("this chat is still running")
		}
		// A locked chat's messages are in the vault: unlock it first.
		var lockState string
		if err := conn.QueryRowContext(ctx, "SELECT lock_state FROM sessions WHERE id=?", target.ID).Scan(&lockState); err == nil && lockState != "" && lockState != session.LockStateUnlocked {
			return fmt.Errorf("unlock this chat before deleting it")
		}
		service := session.NewService(db.New(conn), conn)
		return service.Delete(ctx, target.ID)
	}
	return fmt.Errorf("the saved chat's folder is no longer registered")
}

// DiscardEmpty drops a draft explicitly abandoned by its owner. A user message,
// including an attachment-only message, always protects the conversation.
func (c Catalog) DiscardEmpty(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	conn, err := db.Connect(ctx, c.DataDirectory)
	if err != nil {
		return err
	}
	defer db.Release(c.DataDirectory)
	_, err = conn.ExecContext(ctx, `DELETE FROM sessions WHERE id=? AND parent_session_id IS NULL AND lock_state = ''
 AND NOT EXISTS(SELECT 1 FROM messages WHERE session_id=sessions.id AND role='user')
 AND NOT EXISTS(SELECT 1 FROM messages WHERE session_id=sessions.id AND role='assistant' AND finished_at IS NULL)
 AND NOT EXISTS(SELECT 1 FROM sessions child WHERE child.parent_session_id=sessions.id)`, id)
	return err
}

// Read gives one chat of a registered folder from that folder's own
// database: its record and, with messages, its messages (oldest first).
// The desktop draws the open chats of folders it has not joined with it
// (owner, 2026-10-22: every listed chat stays drawn), so their engines need
// not run. The folder must be registered, so a client cannot name an
// arbitrary database.
func (c Catalog) Read(ctx context.Context, dir, id string, messages bool) (session.Session, []message.Message, error) {
	locations, err := c.locations()
	if err != nil {
		return session.Session{}, nil, err
	}
	for _, project := range locations {
		if project.DataDir == "" || catalogPath(project.Path) != catalogPath(dir) {
			continue
		}
		data := catalogPath(project.DataDir)
		if _, err := os.Stat(filepath.Join(data, "crush.db")); err != nil {
			return session.Session{}, nil, err
		}
		conn, err := db.Connect(ctx, data)
		if err != nil {
			return session.Session{}, nil, err
		}
		defer db.Release(data)
		queries := db.New(conn)
		record, err := session.NewService(queries, conn).Get(ctx, id)
		if err != nil {
			return session.Session{}, nil, err
		}
		// A locked chat's record shows; its messages don't (owner,
		// 2026-11-03).
		if !messages || session.Hidden(record.LockState) {
			return record, nil, nil
		}
		list, err := message.NewService(queries).List(ctx, id)
		return record, list, err
	}
	return session.Session{}, nil, fmt.Errorf("the folder %s is not a registered project", dir)
}
