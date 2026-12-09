#!/usr/bin/env bash
# Installs the built Crush Desktop (Electron, owner 2026-10-20) for this user:
#   ~/.local/lib/crush-desktop/app/            Electron, its program named crush-desktop
#   ~/.local/lib/crush-desktop/app/resources/app/  main.cjs, preload.cjs, the screens
#                                              (dist/) and the helper (crush-desktop-core)
#   ~/.local/bin/crush-desktop                 starts it (the menu entry and the terminal)
# Other files in ~/.local/lib/crush-desktop (a crush build the settings may
# name) are left alone. A previous ~/.local/bin/crush-desktop that is a
# program, not this launcher, is kept as crush-desktop.before-electron.
# On macOS it installs the app bundle instead:
#   /Applications/Crush Desktop.app            (CRUSH_DESKTOP_APP), made with
#                                              @electron/packager as the Mac CI does
#   ~/.local/bin/crush-desktop                 starts it from a terminal, in that folder
# Build first: tests/build.sh. Quit the app before installing (the updater
# sets CRUSH_DESKTOP_LIVE, CRUSH_DESKTOP_LIB, CRUSH_DESKTOP_BIN,
# CRUSH_DESKTOP_APP and CRUSH_DESKTOP_COMMIT).
set -euo pipefail
cd "$(dirname "$0")"
ROOT="$(pwd)"
LIB="${CRUSH_DESKTOP_LIB:-$HOME/.local/lib/crush-desktop/app}"
BIN="${CRUSH_DESKTOP_BIN:-$HOME/.local/bin/crush-desktop}"
# The commit this build is of (build.json, which the updater compares).
COMMIT="${CRUSH_DESKTOP_COMMIT:-$(git rev-parse HEAD 2>/dev/null || true)}"
ELECTRON="$ROOT/node_modules/electron/dist"
CORE="$ROOT/src-tauri/target/release/crush-desktop-core"

if [ "$(uname -s)" = Darwin ]; then
  APP="${CRUSH_DESKTOP_APP:-/Applications/Crush Desktop.app}"
  for need in "$CORE" "$ROOT/dist/index.html"; do
    [ -e "$need" ] || { echo "missing $need: run tests/build.sh first" >&2; exit 1; }
  done
  if [ -z "${CRUSH_DESKTOP_LIVE:-}" ] && pgrep -x "Crush Desktop" >/dev/null; then
    echo "Crush Desktop is running; quit it first" >&2
    exit 1
  fi
  ARCH="$(uname -m)"
  [ "$ARCH" = x86_64 ] && ARCH=x64
  STAGE="$(mktemp -d)"
  trap 'rm -rf "$STAGE"' EXIT
  electron/stage.sh "$STAGE/app"
  printf '{"commit":"%s"}\n' "$COMMIT" >"$STAGE/app/build.json"
  # No asar archive: the helper must stay a file the app can start.
  pnpm dlx @electron/packager@20.3.0 "$STAGE/app" "Crush Desktop" --platform=darwin --arch="$ARCH" \
    --electron-version="$(node -p 'require("electron/package.json").version')" \
    --icon=src-tauri/icons/icon.icns --app-bundle-id=dev.braxten.crush-desktop --no-asar \
    --out="$STAGE/out" --overwrite --quiet
  # A fresh copy beside the old one, then swapped in, so a failed copy leaves the old one.
  mkdir -p "$(dirname "$APP")"
  rm -rf "$APP.new" "$APP.old"
  ditto "$STAGE/out/Crush Desktop-darwin-$ARCH/Crush Desktop.app" "$APP.new"
  [ -d "$APP" ] && mv "$APP" "$APP.old"
  mv "$APP.new" "$APP"
  rm -rf "$APP.old"
  # The launcher: starts the app in the terminal's folder.
  if [ -f "$BIN" ] && ! grep -q "Contents/MacOS/Crush Desktop" "$BIN" 2>/dev/null; then
    mv "$BIN" "$BIN.before-mac"
  fi
  mkdir -p "$(dirname "$BIN")"
  cat >"$BIN" <<EOS
#!/bin/sh
# Crush Desktop (Electron); installed by $ROOT/install.sh.
exec "$APP/Contents/MacOS/Crush Desktop" "\$@"
EOS
  chmod +x "$BIN"
  echo "installed: $APP (launcher $BIN)"
  exit 0
fi

for need in "$ELECTRON/electron" "$CORE" "$ROOT/dist/index.html"; do
  [ -e "$need" ] || { echo "missing $need: run tests/build.sh first" >&2; exit 1; }
done
# The updater (update.sh) installs while the app runs, then restarts it: the
# running app keeps its old files until then (the folder is swapped whole).
if [ -z "${CRUSH_DESKTOP_LIVE:-}" ] && pgrep -x crush-desktop >/dev/null; then
  echo "Crush Desktop is running; quit it first" >&2
  exit 1
fi

# A fresh copy in a new folder, then swapped in, so a failed copy leaves the old one.
NEW="$LIB.new"
rm -rf "$NEW"
mkdir -p "$NEW"
cp -a "$ELECTRON/." "$NEW/"
mv "$NEW/electron" "$NEW/crush-desktop"
electron/stage.sh "$NEW/resources/app"
printf '{"commit":"%s"}\n' "$COMMIT" >"$NEW/resources/app/build.json"
rm -rf "$LIB.old"
[ -d "$LIB" ] && mv "$LIB" "$LIB.old"
mv "$NEW" "$LIB"
rm -rf "$LIB.old"

# The launcher.
if [ -f "$BIN" ] && ! grep -q "crush-desktop/app/crush-desktop" "$BIN" 2>/dev/null; then
  mv "$BIN" "$BIN.before-electron"
fi
mkdir -p "$(dirname "$BIN")"
cat >"$BIN" <<EOS
#!/bin/sh
# Crush Desktop (Electron); installed by $ROOT/install.sh.
exec "$LIB/crush-desktop" "\$@"
EOS
chmod +x "$BIN"
echo "installed: $BIN -> $LIB"
"$BIN" --version
