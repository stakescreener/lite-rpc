#!/usr/bin/env bash
# Adds an icon that starts the node and opens its dashboard:
#   macOS: "Lite RPC" in the Applications folder of your home folder
#   Linux: "StakeScreener Lite RPC" in the applications menu
# ./scripts/icon.sh --remove deletes it again. Run it again after moving this folder.
set -euo pipefail
cd "$(dirname "$0")/.."
HERE=$(pwd)

case "$(uname -s)" in
  Darwin)
    APP="$HOME/Applications/Lite RPC.app"
    # Only ever touch an app made by this script.
    if [ -e "$APP" ] && [ ! -e "$APP/Contents/Resources/lite-rpc-folder" ]; then
      echo "$APP exists and is not from this script; left alone." >&2
      exit 1
    fi
    rm -rf "$APP"
    [ "${1:-}" = --remove ] && exit 0
    mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"
    cp icon/lite-rpc.icns "$APP/Contents/Resources/"
    printf '%s' "$HERE" > "$APP/Contents/Resources/lite-rpc-folder"
    cat > "$APP/Contents/Info.plist" <<'XML'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleName</key><string>Lite RPC</string>
<key>CFBundleIdentifier</key><string>com.stakescreener.lite-rpc.open</string>
<key>CFBundleExecutable</key><string>open</string>
<key>CFBundleIconFile</key><string>lite-rpc</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>CFBundleVersion</key><string>1</string>
<key>LSUIElement</key><true/>
</dict></plist>
XML
    cat > "$APP/Contents/MacOS/open" <<'SH'
#!/bin/bash
DIR=$(cat "$(dirname "$0")/../Resources/lite-rpc-folder")
if [ ! -f "$DIR/scripts/open.sh" ]; then
  osascript -e 'display dialog "The lite-rpc folder was moved or deleted. Run scripts/icon.sh in its deploy folder again." with title "StakeScreener Lite RPC" buttons {"OK"}'
  exit 1
fi
exec /bin/bash "$DIR/scripts/open.sh" </dev/null >/dev/null 2>&1
SH
    chmod +x "$APP/Contents/MacOS/open"
    echo "Icon added: $APP"
    echo "This is the Applications folder in your home folder, not the main one:"
    echo "in Finder press Shift+Cmd+H, then open Applications." ;;
  Linux)
    if [ "$(id -u)" = 0 ] && [ -n "${SUDO_USER:-}" ]; then
      echo "Run as root: no icon added. Run scripts/icon.sh as your own user for one."
      exit 0
    fi
    FILE="${XDG_DATA_HOME:-$HOME/.local/share}/applications/stakescreener-lite-rpc.desktop"
    rm -f "$FILE"
    [ "${1:-}" = --remove ] && exit 0
    case "$HERE" in *[\"\`\$\\%]*) echo "This folder's name has characters that a menu entry cannot hold; no icon added." >&2; exit 1 ;; esac
    mkdir -p "$(dirname "$FILE")"
    cat > "$FILE" <<DESKTOP
[Desktop Entry]
Type=Application
Name=StakeScreener Lite RPC
Comment=Start the PulseChain node and open its dashboard
Exec=bash "$HERE/scripts/open.sh"
Icon=$HERE/icon/lite-rpc.png
Terminal=false
Categories=Network;
DESKTOP
    echo "Icon added to the applications menu: StakeScreener Lite RPC"
    docker info >/dev/null 2>&1 ||
      echo "Your user cannot use Docker, so the icon opens and wakes the node but cannot start a stopped one." ;;
  *) echo "On Windows, run scripts\\icon.ps1 instead." >&2; exit 1 ;;
esac
