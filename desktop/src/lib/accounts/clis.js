// The agent CLIs Settings → Accounts lists, in the sidebar's order (owner,
// 2026-10-24): the command that signs one in, and whether the tool can keep
// more than one login (internal/config/accounts.go, AccountKinds).
export const AGENT_CLIS = [
  { kind: "claude-code", name: "Claude Code", login: ["claude", "auth", "login"], accounts: true },
  { kind: "codex-cli", name: "Codex", login: ["codex", "login"], accounts: true },
  // Grok shows only its CLI accounts; the xAI subscription sign-in row is
  // gone (owner, 2026-10-24).
  { kind: "grok-cli", name: "Grok", login: ["grok", "login"], accounts: true },
  // AGY has no login subcommand: started with no arguments it asks the user
  // to sign in (since 1.5.13 `agy models` only says to sign in first), and
  // the user quits it once signed in. OpenCode's `auth login` asks its
  // questions in a terminal, so both run in a tab.
  { kind: "agy-cli", name: "Antigravity", login: ["agy"], accounts: true, terminal: true },
  { kind: "opencode-cli", name: "OpenCode Go", login: ["opencode", "auth", "login"], accounts: false, terminal: true },
  { kind: "opencode-zen-cli", name: "OpenCode Zen", login: ["opencode", "auth", "login"], accounts: false, terminal: true },
  // Command Code's Go plan pays only inside its own CLI (owner,
  // 2026-12-08); its login opens the browser from a terminal.
  { kind: "commandcode-cli", name: "Command Code", login: ["commandcode", "login"], accounts: false, terminal: true },
];

export function cliOf(kind) {
  return AGENT_CLIS.find((cli) => cli.kind === kind) ?? null;
}

// Agent CLIs that require a sign-in (OpenCode Zen's free tier runs without
// one) and are currently signed out, so the model picker can hide them while
// Settings → Accounts keeps them available to sign back in.
export function signedOutCLIs({ accounts = [], accountsLoaded = false, cliSignedIn = null, cliLoaded = false, cfg = null } = {}) {
  const out = new Set();
  if (accountsLoaded) {
    for (const cli of AGENT_CLIS) {
      if (!cli.accounts) continue;
      const known = (accounts ?? []).filter((a) => a.kind === cli.kind);
      if (known.length > 0 && !known.some((a) => a.signed_in)) out.add(cli.kind);
    }
  }
  if (cliLoaded && cliSignedIn?.["opencode-cli"] === false) {
    const p = cfg?.providers?.get?.("opencode-cli");
    if (!p?.has_api_key && !p?.has_oauth) out.add("opencode-cli");
  }
  if (cliLoaded && cliSignedIn?.["commandcode-cli"] === false) out.add("commandcode-cli");
  return out;
}
