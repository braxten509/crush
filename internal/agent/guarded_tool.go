package agent

import (
	"context"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/secretguard"
)

// guardedTool refuses tool calls that would read a secrets folder or
// another chat's private folder, and shell commands that start an agent
// CLI instead of using crush spawn (crush bg runs through it too). It sits
// inside any hooks, so it checks the input after hooks rewrite it, and it
// applies to sub-agents too.
type guardedTool struct {
	fantasy.AgentTool
}

func guardTools(tools []fantasy.AgentTool) []fantasy.AgentTool {
	out := make([]fantasy.AgentTool, len(tools))
	for i, tool := range tools {
		out[i] = guardedTool{tool}
	}
	return out
}

type guardedWorkDirKey struct{}

func withGuardedWorkDir(ctx context.Context, dir string) context.Context {
	return context.WithValue(ctx, guardedWorkDirKey{}, dir)
}

func (g guardedTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	if secretguard.Blocks(call.Name, []byte(call.Input)) {
		return fantasy.NewTextErrorResponse(secretguard.Reason), nil
	}
	if secretguard.BlocksWalletRead(call.Name, []byte(call.Input)) {
		return fantasy.NewTextErrorResponse(secretguard.WalletReason), nil
	}
	if secretguard.BlocksChatFolders(call.Name, []byte(call.Input), allowedChatFolders(ctx)) {
		return fantasy.NewTextErrorResponse(secretguard.ChatFolderReason), nil
	}
	if secretguard.BlocksLawsInDir(call.Name, []byte(call.Input), ownWorkDir(ctx)) {
		return fantasy.NewTextErrorResponse(secretguard.LawsReason), nil
	}
	if call.Name == tools.BashToolName && secretguard.BlocksAgentCLI([]byte(call.Input)) {
		return fantasy.NewTextErrorResponse(secretguard.AgentCLIReason), nil
	}
	return g.AgentTool.Run(ctx, call)
}

// ownChatFolder is the chat folder the turn's shell environment names, or
// "" when the turn has none.
func ownChatFolder(ctx context.Context) string {
	return envValue(tools.GetContextValue(ctx, tools.ShellEnvContextKey, []string(nil)), secretguard.ChatFolderEnv)
}

// parentChatFolders lists parent branch folders from the turn's shell environment.
func parentChatFolders(ctx context.Context) []string {
	return secretguard.SplitChatFolders(envValue(tools.GetContextValue(ctx, tools.ShellEnvContextKey, []string(nil)), secretguard.ParentChatFoldersEnv))
}

func allowedChatFolders(ctx context.Context) []string {
	env := tools.GetContextValue(ctx, tools.ShellEnvContextKey, []string(nil))
	return secretguard.AllowedChatFolders(envValue(env, secretguard.ChatFolderEnv), envValue(env, secretguard.ParentChatFoldersEnv))
}

// ownWorkDir is the directory the guarded command or tool runs in, when known.
func ownWorkDir(ctx context.Context) string {
	if dir, ok := ctx.Value(guardedWorkDirKey{}).(string); ok && dir != "" {
		return dir
	}
	return envValue(tools.GetContextValue(ctx, tools.ShellEnvContextKey, []string(nil)), TasksDirEnv)
}
