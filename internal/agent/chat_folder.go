package agent

// Each chat gets a private scratch folder, ~/.cache/crush-chats/<chat id>,
// shared by its helpers (they find it through their parent chats) and kept
// across model switches. secretguard refuses tool calls that name another
// chat's folder. At most chatFolderLimit folders are kept; the least
// recently used go first (owner, 2026-11-10).

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/secretguard"
	"github.com/charmbracelet/crush/internal/session"
)

// chatFolderLimit is how many chat folders the cache folder may hold.
const chatFolderLimit = 50

// chatFoldersRoot is where chat folders live. Tests get none unless they
// set it, so they never touch the real cache folder.
var chatFoldersRoot = func() string {
	if testing.Testing() {
		return ""
	}
	return secretguard.ChatFoldersRoot()
}

// topChatID follows a session's parent chats up to the chat the user
// opened.
func topChatID(ctx context.Context, sessions session.Service, sessionID string) string {
	id := sessionID
	if sessions == nil {
		return id
	}
	for range 16 {
		s, err := sessions.Get(ctx, id)
		if err != nil || s.ParentSessionID == "" {
			return id
		}
		id = s.ParentSessionID
	}
	return id
}

// chatFolder makes (or marks as just used) the private folder of the chat
// sessionID belongs to, trims the folder list, and returns the folder, or
// "" when it can't be made.
func chatFolder(ctx context.Context, sessions session.Service, sessionID string) string {
	own, _ := chatFolders(ctx, sessions, nil, sessionID)
	return own
}

// chatFolders returns the chat's own scratch folder plus the folders of any
// parent chats it was branched from (nearest parent first). Existing parent
// folders are refreshed and protected from pruning alongside the chat's own.
func chatFolders(ctx context.Context, sessions session.Service, origins message.BranchOrigins, sessionID string) (string, []string) {
	if sessionID == "" {
		return "", nil
	}
	topID := topChatID(ctx, sessions, sessionID)
	id := filepath.Base(topID)
	if id == "." || id == "/" || id == ".." {
		return "", nil
	}
	root := chatFoldersRoot()
	if root == "" {
		return "", nil
	}
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		slog.Warn("Could not make the chat folder", "dir", dir, "error", err)
		return "", nil
	}
	now := time.Now()
	_ = os.Chtimes(dir, now, now)

	keep := map[string]bool{id: true}
	var parents []string
	if origins != nil {
		seen := map[string]bool{topID: true}
		cur := topID
		for range 16 {
			link, ok, err := origins.BranchOrigin(ctx, cur)
			if err != nil || !ok || link.ParentSessionID == "" {
				break
			}
			parentTop := topChatID(ctx, sessions, link.ParentSessionID)
			if seen[parentTop] {
				break
			}
			seen[parentTop] = true
			cur = parentTop
			parentName := filepath.Base(parentTop)
			if parentName == "." || parentName == "/" || parentName == ".." {
				continue
			}
			keep[parentName] = true
			parentDir := filepath.Join(root, parentName)
			if _, err := os.Stat(parentDir); err == nil {
				_ = os.Chtimes(parentDir, now, now)
			}
			parents = append(parents, parentDir)
		}
	}

	trimChatFoldersKeeping(root, keep, chatFolderLimit)
	return dir, parents
}

// trimChatFolders deletes the least recently used chat folders in root,
// never keep, until at most limit are left.
func trimChatFolders(root, keep string, limit int) {
	trimChatFoldersKeeping(root, map[string]bool{keep: true}, limit)
}

func trimChatFoldersKeeping(root string, keep map[string]bool, limit int) {
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) <= limit {
		return
	}
	type folder struct {
		name string
		used time.Time
	}
	var folders []folder
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !entry.IsDir() || keep[entry.Name()] {
			continue
		}
		folders = append(folders, folder{entry.Name(), info.ModTime()})
	}
	sort.Slice(folders, func(i, j int) bool { return folders[i].used.Before(folders[j].used) })
	extra := len(entries) - limit
	for _, f := range folders[:min(extra, len(folders))] {
		if err := os.RemoveAll(filepath.Join(root, f.name)); err != nil {
			slog.Warn("Could not delete an old chat folder", "name", f.name, "error", err)
		}
	}
}

// chatFolderNote tells an agent where its chat's scratch folder is, plus any
// parent branch folders it also has full access to.
func chatFolderNote(dir string, parents ...string) string {
	if dir == "" {
		return ""
	}
	parentLine := ""
	if len(parents) == 1 {
		parentLine = fmt.Sprintf("\nBecause this chat was branched from an earlier chat, you also have full\naccess to its parent chat's folder: %s.", parents[0])
	} else if len(parents) > 1 {
		parentLine = fmt.Sprintf("\nBecause this chat was branched from earlier chats, you also have full\naccess to their parent chat folders: %s.", strings.Join(parents, ", "))
	}
	return fmt.Sprintf(`<crush_chat_folder>
This chat's private scratch folder is %s. Put all scratch work you make
(sketches, pictures, downloads, notes, temporary files) there instead of
elsewhere in ~/.cache. Helpers this chat starts share it.%s Other chats'
folders next to it are off limits: Crush refuses commands that name them.
Only the 50 most recently used chat folders are kept, so keep anything worth
saving in the project instead.
</crush_chat_folder>`, dir, parentLine)
}

// envValue is the value of key in a list of KEY=value entries.
func envValue(env []string, key string) string {
	for _, variable := range env {
		if value, ok := strings.CutPrefix(variable, key+"="); ok {
			return value
		}
	}
	return ""
}
