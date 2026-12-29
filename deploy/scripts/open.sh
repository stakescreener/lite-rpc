#!/usr/bin/env bash
# Starts the node if it is stopped or asleep and opens its dashboard. This is
# what the desktop icon does (see icon.sh). Messages are shown in a window
# when there is no terminal.
set -euo pipefail
cd "$(dirname "$0")/.."

say() {
  if [ -t 2 ]; then
    printf '%s\n' "$1" >&2
  elif [ "$(uname -s)" = Darwin ]; then
    osascript -e 'on run a' -e 'display dialog (item 1 of a) with title "StakeScreener Lite RPC" buttons {"OK"} default button 1' -e 'end run' "$1" >/dev/null 2>&1 || true
  elif command -v zenity >/dev/null 2>&1; then
    zenity --info --title="StakeScreener Lite RPC" --text="$1" 2>/dev/null || true
  elif command -v kdialog >/dev/null 2>&1; then
    kdialog --title "StakeScreener Lite RPC" --msgbox "$1" 2>/dev/null || true
  elif command -v notify-send >/dev/null 2>&1; then
    notify-send "StakeScreener Lite RPC" "$1" || true
  fi
}

PORT=$(grep '^RPC_PORT=' .env | cut -d= -f2 | tr -d '\r' || true)
URL="http://127.0.0.1:${PORT:-8545}"
answers() { curl -s --max-time 3 -o /dev/null "$URL/ready"; }

# A node that runs or sleeps answers by itself; Docker is only needed to start
# a stopped one.
if ! answers; then
  . scripts/require-docker.sh
  docker_fail() { # replaces the one that only prints
    say "$1"
    exit 1
  }
  require_docker
  OUT=$(docker compose up -d --no-build 2>&1) ||
    docker_fail "The node could not be started. Run the setup script again. Docker says: $(printf '%s' "$OUT" | tail -n 3)"
  # The dashboard also shows a node that is still starting or that has a problem.
  for _ in $(seq 60); do
    answers && break
    sleep 1
  done
fi
curl -s --max-time 5 -o /dev/null -X POST "$URL/wake" || true

# mac_browser prints the path of the default browser and whether it has started
# (1 or 0) in this user's session. It only asks macOS, not the browser.
mac_browser() {
  osascript -l JavaScript - "$URL" 2>/dev/null <<'JS'
ObjC.import("AppKit");
function run(argv) {
  const app = $.NSWorkspace.sharedWorkspace.URLForApplicationToOpenURL($.NSURL.URLWithString(argv[0]));
  const id = $.NSBundle.bundleWithURL(app).bundleIdentifier;
  const list = $.NSRunningApplication.runningApplicationsWithBundleIdentifier(id);
  let up = 0;
  for (let i = 0; i < list.count; i++) if (list.objectAtIndex(i).finishedLaunching) up = 1;
  return up + " " + app.path.js;
}
JS
}

# mac_open opens the dashboard. A browser that is closed is started first: with
# Chrome closed, its start page appeared instead of the dashboard.
mac_open() {
  local b
  b=$(mac_browser) || b=""
  case "$b" in
    "0 /"*)
      if open -a "${b#0 }"; then
        for _ in $(seq 20); do
          case "$(mac_browser)" in "1 "*) break ;; esac
          sleep 0.5
        done
        sleep 2 # for its first window
      fi ;;
  esac
  open "$URL/dashboard"
}

case "$(uname -s)" in
  Darwin) mac_open ;;
  MINGW* | MSYS* | CYGWIN*) cmd //c start "" "$URL/dashboard" ;;
  *) xdg-open "$URL/dashboard" >/dev/null 2>&1 || say "The node is running. Open $URL in a browser." ;;
esac
