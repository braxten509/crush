#!/usr/bin/env bash
# Installs Crush Desktop and the terminal crush on a Mac in one step. It
# checks the tools the build needs, then runs the app's own updater
# (update.sh run): a fresh copy of the fork's main branch is built (the
# screens, the helper, crush) and, only when every build passed, installed:
#   /Applications/Crush Desktop.app   the app (install.sh)
#   ~/.local/bin/crush-desktop        starts it from a terminal
#   the crush on PATH                 (else ~/.local/bin/crush); the old one is
#                                     backed up to ~/.local/state/crush/binary-backups
# Later updates come from the app's update button, which runs the same steps.
#
# From a checkout:     desktop/install-mac.sh
# Without a checkout:  curl -fsSL https://raw.githubusercontent.com/braxten509/crush/main/desktop/install-mac.sh | bash
# The updater's settings (CRUSH_UPDATE_REPO, CRUSH_UPDATE_BRANCH, ...) apply.
set -euo pipefail

REPO="${CRUSH_UPDATE_REPO:-https://github.com/braxten509/crush.git}"
BRANCH="${CRUSH_UPDATE_BRANCH:-main}"
RAW="${CRUSH_INSTALL_RAW:-https://raw.githubusercontent.com/braxten509/crush/$BRANCH/desktop/update.sh}"

say() { printf '%s\n' "$*"; }
die() { printf 'install-mac: %s\n' "$*" >&2; exit 1; }

[ "$(uname -s)" = Darwin ] || die "this installer is for macOS; on Linux use desktop/tests/build.sh and desktop/install.sh"
[ "$(uname -m)" = arm64 ] || say "Note: this fork targets Apple Silicon Macs; an Intel Mac may work but is not tested."

USER_PATH="$PATH"
export PATH="$HOME/.cargo/bin:$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:$PATH"
# nvm's node is only on PATH once nvm is loaded.
if ! command -v node >/dev/null && [ -s "${NVM_DIR:-$HOME/.nvm}/nvm.sh" ]; then
  # shellcheck disable=SC1091
  . "${NVM_DIR:-$HOME/.nvm}/nvm.sh" >/dev/null 2>&1 || true
fi

missing=()
xcode-select -p >/dev/null 2>&1 || missing+=("Xcode command line tools: xcode-select --install")
command -v git >/dev/null || missing+=("git: xcode-select --install")
command -v go >/dev/null || missing+=("Go: brew install go (or https://go.dev/dl)")
command -v node >/dev/null || missing+=("Node 22 or newer: brew install node (or nvm)")
command -v cargo >/dev/null || missing+=("Rust: https://rustup.rs")
command -v python3 >/dev/null || missing+=("python3: xcode-select --install")
command -v perl >/dev/null || missing+=("perl")
if [ ${#missing[@]} -gt 0 ]; then
  say "Install these first, then run this again:"
  for m in "${missing[@]}"; do say "  - $m"; done
  exit 1
fi
if ! command -v pnpm >/dev/null; then
  say "Installing pnpm (npm install -g pnpm)..."
  npm install -g pnpm@12.13.0 >/dev/null || die "could not install pnpm; install it (https://pnpm.io/installation) and run this again"
fi

if pgrep -x "Crush Desktop" >/dev/null; then
  die "Crush Desktop is running; quit it first (or use its update button)"
fi

# The updater: beside this script in a checkout, else fetched from the fork.
HERE="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" 2>/dev/null && pwd || true)"
UPDATER="$HERE/update.sh"
if [ -z "$HERE" ] || [ ! -f "$UPDATER" ]; then
  TMP="$(mktemp -d)"
  trap 'rm -rf "$TMP"' EXIT
  UPDATER="$TMP/update.sh"
  curl -fsSL "$RAW" -o "$UPDATER" || die "could not download the updater from $RAW"
fi

WORK="${CRUSH_UPDATE_WORK:-${XDG_CACHE_HOME:-$HOME/.cache}/crush-desktop-update}"
say "Building Crush Desktop and crush from $REPO ($BRANCH). This takes several minutes."
say "Progress: $WORK/update.log"
set +e
answer="$(CRUSH_UPDATE_REPO="$REPO" CRUSH_UPDATE_BRANCH="$BRANCH" GIT_TERMINAL_PROMPT=0 bash "$UPDATER" run | tail -n 1)"
set -e
python3 - "$answer" <<'EOF' || exit 1
import json, sys
try:
    a = json.loads(sys.argv[1])
except Exception:
    print("install-mac: the updater gave no answer"); sys.exit(1)
if not a.get("ok"):
    print(f"install-mac: {a.get('error', 'the install failed')}\nDetails: {a.get('log', '')}"); sys.exit(1)
print(f"Installed Crush Desktop and crush {a.get('version', '')} ({a.get('commit', '')[:8]}).")
EOF

CRUSH_BIN="$(command -v crush || echo "$HOME/.local/bin/crush")"
case ":$USER_PATH:" in
  *":$(dirname "$CRUSH_BIN"):"*) ;;
  *) say "Add $(dirname "$CRUSH_BIN") to your PATH so the app and your terminal find crush." ;;
esac
say "Open Crush Desktop from Applications, or run crush-desktop in a terminal."
