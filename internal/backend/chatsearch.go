package backend

import (
	"context"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/charmbracelet/crush/internal/chatsearch"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/projects"
)

func (b *Backend) chatSearchService() (*chatsearch.Service, error) {
	b.chatSearchMu.Lock()
	defer b.chatSearchMu.Unlock()
	if b.chatSearch != nil {
		return b.chatSearch, nil
	}
	svc, err := chatsearch.NewService("", func() *config.Config {
		if b.cfg == nil {
			return nil
		}
		return b.cfg.Config()
	})
	if err != nil {
		return nil, err
	}
	b.chatSearch = svc
	return svc, nil
}

func (b *Backend) closeChatSearch() {
	b.chatSearchMu.Lock()
	svc := b.chatSearch
	b.chatSearch = nil
	b.chatSearchMu.Unlock()
	if svc != nil {
		_ = svc.Close()
	}
}

// SearchChats runs hybrid word + meaning search across indexed chats.
func (b *Backend) SearchChats(ctx context.Context, workspaceID, query, folder string, limit int) ([]chatsearch.Result, error) {
	if _, err := b.GetWorkspace(workspaceID); err != nil {
		return nil, err
	}
	svc, err := b.chatSearchService()
	if err != nil {
		return nil, err
	}
	return svc.Search(ctx, query, folder, limit)
}

// ChatSearchStatus returns background indexing progress and indexed count.
func (b *Backend) ChatSearchStatus(ctx context.Context, workspaceID string) (chatsearch.Status, error) {
	if _, err := b.GetWorkspace(workspaceID); err != nil {
		return chatsearch.Status{}, err
	}
	svc, err := b.chatSearchService()
	if err != nil {
		return chatsearch.Status{}, err
	}
	return svc.Status(ctx), nil
}

// IndexChat queues a closed chat for background embedding if the setting is on.
func (b *Backend) IndexChat(ctx context.Context, workspaceID, dir, sessionID string) error {
	ws, err := b.GetWorkspace(workspaceID)
	if err != nil {
		return err
	}
	svc, err := b.chatSearchService()
	if err != nil {
		return err
	}
	if !svc.Enabled() || sessionID == "" {
		return nil
	}
	targetDir, dataDir := b.resolveProjectDirs(ws, dir)
	if dataDir == "" {
		return nil
	}
	svc.IndexSessionAsync(targetDir, dataDir, sessionID)
	return nil
}

// SyncChatSearchSetting starts or stops background indexing of older closed
// chats when options.auto_embed_chats is toggled.
func (b *Backend) SyncChatSearchSetting(enabled bool) {
	svc, err := b.chatSearchService()
	if err != nil {
		slog.Warn("Failed to open chat search service", "error", err)
		return
	}
	if enabled {
		svc.StartBackfill()
	} else {
		svc.StopBackfill()
	}
}

// RemoveChatFromSearch removes a deleted chat from the search index.
func (b *Backend) RemoveChatFromSearch(ctx context.Context, sessionID, dataDir string) {
	if sessionID == "" {
		return
	}
	svc, err := b.chatSearchService()
	if err != nil {
		return
	}
	_ = svc.DeleteSession(ctx, sessionID, dataDir)
}

// PurgeChatFromSearch removes a locked chat from the search index and compacts
// the index so deleted plaintext does not remain on disk.
func (b *Backend) PurgeChatFromSearch(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	svc, err := b.chatSearchService()
	if err != nil {
		return err
	}
	purgeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	return svc.PurgeSession(purgeCtx, sessionID)
}

// RenameChatInSearch updates a chat's title in the search index.
func (b *Backend) RenameChatInSearch(ctx context.Context, sessionID, dataDir, title string) {
	if sessionID == "" || dataDir == "" || title == "" {
		return
	}
	svc, err := b.chatSearchService()
	if err != nil {
		return
	}
	_ = svc.RenameSession(ctx, sessionID, dataDir, title)
}

func (b *Backend) resolveProjectDirs(ws *Workspace, dir string) (projectDir, dataDir string) {
	if dir != "" {
		clean := filepath.Clean(dir)
		if ws != nil && filepath.Clean(ws.Path) == clean {
			return ws.Path, ws.Cfg.Config().Options.DataDirectory
		}
		if list, err := projects.Load(); err == nil {
			for _, p := range list.Projects {
				if filepath.Clean(p.Path) == clean {
					dd := p.DataDir
					if dd == "" {
						dd = filepath.Join(p.Path, ".crush")
					}
					return p.Path, dd
				}
			}
		}
		return clean, filepath.Join(clean, ".crush")
	}
	if ws != nil && ws.Cfg != nil && ws.Cfg.Config().Options != nil {
		return ws.Path, ws.Cfg.Config().Options.DataDirectory
	}
	return "", ""
}
