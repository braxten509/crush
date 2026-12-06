package message

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTreeBranchesRemainSeparate(t *testing.T) {
	svc, id := newTestService(t)
	ctx := t.Context()
	tree := svc.(TreeService)
	create := func(text string, role MessageRole) Message {
		msg, err := svc.Create(ctx, id, CreateMessageParams{Role: role, Parts: []ContentPart{TextContent{Text: text}}})
		require.NoError(t, err)
		return msg
	}
	root := create("root", User)
	old := create("old reply", Assistant)
	startRev, err := tree.TreeRevision(ctx, id)
	require.NoError(t, err)
	require.NoError(t, tree.LabelTree(ctx, id, old.ID, "original"))
	require.NoError(t, tree.SwitchTree(ctx, id, root.ID))
	create("alternative", User)
	alternate := create("new reply", Assistant)
	msgs, err := svc.List(ctx, id)
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	require.Equal(t, alternate.ID, msgs[2].ID)
	for _, msg := range msgs {
		require.NotEqual(t, old.ID, msg.ID)
	}
	require.NoError(t, tree.SwitchTree(ctx, id, old.ID))
	msgs, err = svc.List(ctx, id)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Equal(t, old.ID, msgs[1].ID)
	nodes, err := tree.Tree(ctx, id)
	require.NoError(t, err)
	require.Len(t, nodes, 4)
	require.Equal(t, "original", nodes[1].Label)
	rev, err := tree.TreeRevision(ctx, id)
	require.NoError(t, err)
	require.Greater(t, rev, startRev, "switching branches moves the revision")
	require.Error(t, tree.SwitchTree(ctx, "wrong-session", old.ID))
	require.NoError(t, tree.SwitchTree(ctx, id, alternate.ID))
	last, err := svc.GetLastAssistantMessage(ctx, id)
	require.NoError(t, err)
	require.Equal(t, alternate.ID, last.ID)
}

func TestTreeSummaryDoesNotLeakAcrossBranches(t *testing.T) {
	svc, id := newTestService(t)
	ctx := t.Context()
	tree := svc.(TreeService)
	root, err := svc.Create(ctx, id, CreateMessageParams{Role: User})
	require.NoError(t, err)
	summary, err := svc.Create(ctx, id, CreateMessageParams{Role: Assistant, IsSummaryMessage: true})
	require.NoError(t, err)
	_, err = svc.Create(ctx, id, CreateMessageParams{Role: User})
	require.NoError(t, err)
	require.NoError(t, tree.SwitchTree(ctx, id, root.ID))
	alternate, err := svc.Create(ctx, id, CreateMessageParams{Role: User})
	require.NoError(t, err)
	msgs, err := svc.ListFromSummary(ctx, id, summary.ID)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Equal(t, alternate.ID, msgs[1].ID)
}

func TestTreeFailedSummaryDeletionPreservesChildren(t *testing.T) {
	svc, id := newTestService(t)
	ctx := t.Context()
	root, err := svc.Create(ctx, id, CreateMessageParams{Role: User})
	require.NoError(t, err)
	placeholder, err := svc.Create(ctx, id, CreateMessageParams{Role: Assistant, IsSummaryMessage: true})
	require.NoError(t, err)
	child, err := svc.Create(ctx, id, CreateMessageParams{Role: User})
	require.NoError(t, err)
	require.NoError(t, svc.Delete(ctx, placeholder.ID))
	msgs, err := svc.List(ctx, id)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	require.Equal(t, root.ID, msgs[0].ID)
	require.Equal(t, child.ID, msgs[1].ID)
}

func TestTreeRootCloneForkAndBoundedPreviews(t *testing.T) {
	svc, id := newTestService(t)
	ctx := t.Context()
	tree := svc.(TreeService)
	root, err := svc.Create(ctx, id, CreateMessageParams{Role: User, Parts: []ContentPart{TextContent{Text: "root"}}})
	require.NoError(t, err)
	reply, err := svc.Create(ctx, id, CreateMessageParams{Role: Assistant, Parts: []ContentPart{TextContent{Text: strings.Repeat("x", 10000)}}})
	require.NoError(t, err)
	prompt, err := svc.Create(ctx, id, CreateMessageParams{Role: User, Parts: []ContentPart{TextContent{Text: "edit me"}}})
	require.NoError(t, err)
	clone, _, err := tree.CopyTree(ctx, id, prompt.ID, false)
	require.NoError(t, err)
	copied, err := svc.List(ctx, clone)
	require.NoError(t, err)
	require.Len(t, copied, 3)
	require.NotEqual(t, root.ID, copied[0].ID)
	fork, draft, err := tree.CopyTree(ctx, id, prompt.ID, true)
	require.NoError(t, err)
	require.Equal(t, "edit me", draft)
	copied, err = svc.List(ctx, fork)
	require.NoError(t, err)
	require.Len(t, copied, 2)
	require.Equal(t, reply.Content(), copied[1].Content())
	previews, err := tree.Tree(ctx, id)
	require.NoError(t, err)
	require.LessOrEqual(t, len(previews[1].Message.Content().Text), 240)
	original, err := svc.List(ctx, id)
	require.NoError(t, err)
	require.Len(t, original, 3)
	require.NoError(t, tree.SwitchTree(ctx, id, ""))
	empty, err := svc.List(ctx, id)
	require.NoError(t, err)
	require.Empty(t, empty)
	next, err := svc.Create(ctx, id, CreateMessageParams{Role: User})
	require.NoError(t, err)
	empty, err = svc.List(ctx, id)
	require.NoError(t, err)
	require.Len(t, empty, 1)
	require.Equal(t, next.ID, empty[0].ID)
	require.NoError(t, tree.SwitchTree(ctx, id, prompt.ID))
	original, err = svc.List(ctx, id)
	require.NoError(t, err)
	require.Len(t, original, 3)
}

func TestTreeNoteFailureIsAtomic(t *testing.T) {
	svc, id := newTestService(t)
	ctx := t.Context()
	tree := svc.(TreeService)
	root, err := svc.Create(ctx, id, CreateMessageParams{Role: User})
	require.NoError(t, err)
	require.Error(t, tree.SwitchTreeNote(ctx, id, "missing", BranchSummary{Text: "summary", Model: "test", Provider: "test"}))
	msgs, err := svc.List(ctx, id)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Equal(t, root.ID, msgs[0].ID)
	require.NoError(t, tree.SwitchTreeNote(ctx, id, "", BranchSummary{Text: "summary", Model: "test", Provider: "test"}))
	msgs, err = svc.List(ctx, id)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Equal(t, "summary", msgs[0].Content().Text)
	require.False(t, msgs[0].IsSummaryMessage, "branch notes must not hide destination ancestry")
}

// TreeHead reads the head without reading the tree: the newest message, a
// message switched to, and "" before the first message or for a chat with
// none. It agrees with the tree's own mark.
func TestTreeHeadReadsTheHead(t *testing.T) {
	svc, id := newTestService(t)
	ctx := t.Context()
	tree := svc.(TreeService)
	head := func(sessionID string) string {
		h, err := tree.TreeHead(ctx, sessionID)
		require.NoError(t, err)
		return h
	}
	marked := func() string {
		entries, err := tree.Tree(ctx, id)
		require.NoError(t, err)
		for _, entry := range entries {
			if entry.Active {
				return entry.MessageID
			}
		}
		return ""
	}
	create := func(text string, role MessageRole) Message {
		msg, err := svc.Create(ctx, id, CreateMessageParams{Role: role, Parts: []ContentPart{TextContent{Text: text}}})
		require.NoError(t, err)
		return msg
	}

	require.Empty(t, head(id), "no message yet")
	root := create("root", User)
	reply := create("reply", Assistant)
	require.Equal(t, reply.ID, head(id))
	require.NoError(t, tree.SwitchTree(ctx, id, root.ID))
	require.Equal(t, root.ID, head(id))
	require.Equal(t, marked(), head(id))
	require.NoError(t, tree.SwitchTree(ctx, id, ""))
	require.Empty(t, head(id))
	require.Equal(t, marked(), head(id))
	require.Empty(t, head("no-such-chat"))
}

// TestListPageAndUserAssistantQueries verifies that SQL-paged message reads,
// user-message reads, and last-assistant reads match full-history results
// across user-aligned pages and `before` cursors.
func TestListPageAndUserAssistantQueries(t *testing.T) {
	svc, id := newTestService(t)
	ctx := t.Context()
	paged, ok := svc.(PagedService)
	require.True(t, ok)

	create := func(role MessageRole, text string) Message {
		msg, err := svc.Create(ctx, id, CreateMessageParams{Role: role, Parts: []ContentPart{TextContent{Text: text}}})
		require.NoError(t, err)
		return msg
	}

	u1 := create(User, "u1")
	a1 := create(Assistant, "a1")
	t1 := create(Tool, "t1")
	u2 := create(User, "u2")
	a2 := create(Assistant, "a2")
	t2 := create(Tool, "t2")
	u3 := create(User, "u3")
	a3 := create(Assistant, "a3")

	// Requesting last=2 lands on u3..a3 (starts on user boundary u3).
	page1, err := paged.ListPage(ctx, id, 2, "")
	require.NoError(t, err)
	require.Equal(t, []string{u3.ID, a3.ID}, []string{page1[0].ID, page1[1].ID})

	// Requesting last=2 before u3 lands on a2,t2 and extends back to user u2.
	page2, err := paged.ListPage(ctx, id, 2, u3.ID)
	require.NoError(t, err)
	require.Len(t, page2, 3)
	require.Equal(t, []string{u2.ID, a2.ID, t2.ID}, []string{page2[0].ID, page2[1].ID, page2[2].ID})

	// Requesting before u2 returns the oldest turn u1,a1,t1.
	page3, err := paged.ListPage(ctx, id, 3, u2.ID)
	require.NoError(t, err)
	require.Equal(t, []string{u1.ID, a1.ID, t1.ID}, []string{page3[0].ID, page3[1].ID, page3[2].ID})

	// Unknown before ID returns empty.
	empty, err := paged.ListPage(ctx, id, 2, "does-not-exist")
	require.NoError(t, err)
	require.Empty(t, empty)

	// User messages come back newest first.
	users, err := svc.ListUserMessages(ctx, id)
	require.NoError(t, err)
	require.Equal(t, []string{u3.ID, u2.ID, u1.ID}, []string{users[0].ID, users[1].ID, users[2].ID})

	// Last assistant message returns a3.
	lastAsst, err := svc.GetLastAssistantMessage(ctx, id)
	require.NoError(t, err)
	require.Equal(t, a3.ID, lastAsst.ID)

	// No unresolved tool calls yet.
	unresolved, err := paged.HasUnresolvedToolCall(ctx, id)
	require.NoError(t, err)
	require.False(t, unresolved)

	// A finished assistant message with an orphaned tool_call (e.g., crash
	// between settlement updating the assistant and writing its tool_result)
	// is detected across the full active ancestry even outside the newest page.
	orphanAsst, err := svc.Create(ctx, id, CreateMessageParams{
		Role: Assistant,
		Parts: []ContentPart{
			ToolCall{ID: "tc-orphan", Name: "bash", Finished: true},
			Finish{Reason: FinishReasonToolUse, Time: 1},
		},
	})
	require.NoError(t, err)
	_ = create(User, "u4")
	_ = create(Assistant, "a4")
	unresolved, err = paged.HasUnresolvedToolCall(ctx, id)
	require.NoError(t, err)
	require.True(t, unresolved, "finished assistant with missing tool_result must be detected")

	// Adding the matching tool_result clears it.
	_, err = svc.Create(ctx, id, CreateMessageParams{
		Role:  Tool,
		Parts: []ContentPart{ToolResult{ToolCallID: "tc-orphan", Name: "bash", Content: "done"}},
	})
	require.NoError(t, err)
	unresolved, err = paged.HasUnresolvedToolCall(ctx, id)
	require.NoError(t, err)
	require.False(t, unresolved)

	// ListUpTo walks ancestry rooted at a cutoff even after switching branches.
	tree := svc.(TreeService)
	require.NoError(t, tree.SwitchTree(ctx, id, u2.ID))
	_ = create(Assistant, "alt-branch")
	upTo, err := paged.ListUpTo(ctx, id, orphanAsst.ID)
	require.NoError(t, err)
	require.Equal(t, orphanAsst.ID, upTo[len(upTo)-1].ID)
	require.Equal(t, u1.ID, upTo[0].ID)

	// Missing cutoff returns empty.
	missing, err := paged.ListUpTo(ctx, id, "missing-cutoff")
	require.NoError(t, err)
	require.Empty(t, missing)
}
