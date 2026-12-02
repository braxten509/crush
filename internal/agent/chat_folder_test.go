package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/crush/internal/db"
	"github.com/charmbracelet/crush/internal/secretguard"
	"github.com/stretchr/testify/require"
)

type stubBranchOrigins map[string]string

func (o stubBranchOrigins) BranchOrigin(_ context.Context, sessionID string) (db.ChatLink, bool, error) {
	parent, ok := o[sessionID]
	if !ok {
		return db.ChatLink{}, false, nil
	}
	return db.ChatLink{SessionID: sessionID, ParentSessionID: parent}, true, nil
}

// Branched chats keep their own scratch folder while getting full access to
// their parent and ancestor branch folders; unrelated chats stay blocked.
func TestBranchChatAllowsParentFoldersAndBlocksOthers(t *testing.T) {
	root := filepath.Join(t.TempDir(), secretguard.ChatFoldersName)
	prevRoot := chatFoldersRoot
	chatFoldersRoot = func() string { return root }
	t.Cleanup(func() { chatFoldersRoot = prevRoot })

	origins := stubBranchOrigins{
		"branch-b": "parent-a",
		"parent-a": "root-0",
	}
	own, parents := chatFolders(t.Context(), nil, origins, "branch-b")
	require.Equal(t, filepath.Join(root, "branch-b"), own)
	require.Equal(t, []string{filepath.Join(root, "parent-a"), filepath.Join(root, "root-0")}, parents)

	allowed := secretguard.AllowedChatFolders(own, strings.Join(parents, string(os.PathListSeparator)))
	bash := func(cmd string) []byte {
		b, _ := json.Marshal(map[string]string{"command": cmd})
		return b
	}
	write := func(path string) []byte {
		b, _ := json.Marshal(map[string]string{"file_path": path, "content": "ok"})
		return b
	}
	require.False(t, secretguard.BlocksChatFolders("bash", bash("cp -a "+filepath.Join(root, "parent-a", "a")+" "+filepath.Join(root, "branch-b", "a")), allowed))
	require.False(t, secretguard.BlocksChatFolders("bash", bash("cat "+filepath.Join(root, "root-0", "note.txt")), allowed))
	require.False(t, secretguard.BlocksChatFolders("Write", write(filepath.Join(root, "parent-a", "out.txt")), allowed))
	require.True(t, secretguard.BlocksChatFolders("bash", bash("cat "+filepath.Join(root, "other-chat", "a")), allowed))
	require.True(t, secretguard.BlocksChatFolders("bash", bash("cat "+filepath.Join(root, "parent-a", "..", "other-chat", "a")), allowed))
	require.True(t, secretguard.BlocksChatFolders("bash", bash("ls $CRUSH_PARENT_CHAT_DIRS/../other-chat"), allowed))
	require.True(t, secretguard.BlocksChatFolders("Write", write(filepath.Join(root, "other-chat", "out.txt")), allowed))
}

// The oldest folders go first, the current chat's folder never does.
func TestTrimChatFolders(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	start := time.Now().Add(-time.Hour)
	for i := range 6 {
		dir := filepath.Join(root, fmt.Sprintf("chat%d", i))
		require.NoError(t, os.Mkdir(dir, 0o700))
		used := start.Add(time.Duration(i) * time.Minute)
		require.NoError(t, os.Chtimes(dir, used, used))
	}
	// chat0 is the oldest but is the current chat.
	trimChatFolders(root, "chat0", 4)
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	require.ElementsMatch(t, []string{"chat0", "chat3", "chat4", "chat5"}, names)
}
