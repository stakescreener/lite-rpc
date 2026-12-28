#!/usr/bin/env bash
# One-command startup of the StakeScreener Lite RPC:
#   ./scripts/setup.sh [--lan] [--proxy] [lighthouse|prysm] [--no-wait]
#                      [--always-on] [--build] [--no-icon]
#   --always-on  the node never sleeps (SLEEP_AFTER=0 in .env; default 30m)
#   --build      build the image here instead of downloading it
#   --no-icon    do not add an icon that starts the node
# Experimental validator modes (blocks not yet validated within the slot):
#   ./scripts/setup.sh validator|full --experimental-validator [--validator]
set -euo pipefail
cd "$(dirname "$0")/.."

MODE=rpc
CL=lighthouse
PROXY=0
VALIDATOR=0
EXPERIMENTAL=0
LAN=0
WAIT=1
WAIT_MINUTES=20
ALWAYS_ON=0
BUILD=0
ICON=1
for arg in "$@"; do
  case "$arg" in
    rpc|validator|full) MODE="$arg" ;;
    lighthouse|prysm) CL="$arg" ;;
    --lan) LAN=1 ;;
    --proxy) PROXY=1 ;;
    --validator) VALIDATOR=1 ;;
    --experimental-validator) EXPERIMENTAL=1 ;;
    --no-wait) WAIT=0 ;;
    --always-on) ALWAYS_ON=1 ;;
    --build) BUILD=1 ;;
    --no-icon) ICON=0 ;;
    *) echo "unknown argument: $arg" >&2; exit 2 ;;
  esac
done
NEEDS_EXP=0
{ [ "$MODE" != rpc ] || [ "$VALIDATOR" = 1 ]; } && NEEDS_EXP=1
if [ "$NEEDS_EXP" = 1 ] && [ "$EXPERIMENTAL" = 0 ]; then
  echo "Validator modes are disabled in this release (blocks are not validated fast enough over p2p yet)." >&2
  echo "Use the default rpc mode, or add --experimental-validator to run them anyway." >&2
  exit 2
fi
if [ "$VALIDATOR" = 1 ] && [ "$MODE" = rpc ]; then
  echo "--validator needs mode validator or full" >&2; exit 2
fi
. scripts/require-docker.sh
require_docker

PROFILES="$CL"
[ "$PROXY" = 1 ] && PROFILES="$PROFILES,proxy"
if [ "$VALIDATOR" = 1 ]; then
  if [ "$CL" = prysm ]; then PROFILES="$PROFILES,validator-prysm"; else PROFILES="$PROFILES,validator"; fi
fi

set_env() {
  if grep -q "^$1=" .env; then
    sed -i.bak "s|^$1=.*|$1=$2|" .env && rm -f .env.bak
  else
    printf '\n%s=%s\n' "$1" "$2" >> .env
  fi
}
set_env PULSELITE_MODE "$MODE"
if [ "$NEEDS_EXP" = 1 ]; then
  set_env PULSELITE_EXPERIMENTAL_VALIDATOR true
  set_env LIGHTHOUSE_EXTRA_FLAGS ""
  set_env LH_FRESH_START false
  set_env LH_DB_BUDGET_MB 0
  set_env LH_DB_DIR ""
  set_env LH_BLOCKS_QUOTA ""
else
  set_env PULSELITE_EXPERIMENTAL_VALIDATOR false
  set_env LIGHTHOUSE_EXTRA_FLAGS "--disable-deposit-contract-sync"
  set_env LH_FRESH_START true
  set_env LH_DB_BUDGET_MB 600
  set_env LH_DB_DIR /consensus-db
  set_env LH_BLOCKS_QUOTA 256/86400
fi
set_env COMPOSE_PROFILES "$PROFILES"
# Only lighthouse can sleep together with the node.
if [ "$ALWAYS_ON" = 1 ] || [ "$CL" = prysm ]; then set_env SLEEP_AFTER 0; fi
if [ "$LAN" = 1 ]; then set_env RPC_BIND 0.0.0.0; else set_env RPC_BIND 127.0.0.1; fi

# A host-path DATA_DIR gets its JWT here; a named volume gets it from pulselite.
DATA_DIR=$(grep '^DATA_DIR=' .env | cut -d= -f2- | tr -d '\r')
case "$DATA_DIR" in
  .*|/*)
    mkdir -p "$DATA_DIR"
    if [ ! -s "$DATA_DIR/jwt.hex" ]; then
      openssl rand -hex 32 | tr -d '\n' > "$DATA_DIR/jwt.hex"
      echo "Created shared JWT secret $DATA_DIR/jwt.hex"
    fi ;;
esac

# The published lighthouse image needs a CPU with the ADX instructions; without
# them it crashes over and over (exit code 132). Check inside a container, where
# the flags are visible on every OS, and build the portable variant if needed.
PORTABLE=pulselite-lighthouse:v2.5.1-portable
LH_IMAGE=$(grep '^LIGHTHOUSE_IMAGE=' .env | cut -d= -f2- | tr -d '\r' || true)
if [ "$CL" = lighthouse ] && { [ -z "$LH_IMAGE" ] || [ "$LH_IMAGE" = "$PORTABLE" ]; }; then
  LH_VERSION=$(grep '^LIGHTHOUSE_PULSE_VERSION=' .env | cut -d= -f2 | tr -d '\r' || true)
  LH_VERSION=${LH_VERSION:-v2.5.1}
  echo "Checking whether this CPU can run the consensus client (downloads its image the first time)..."
  RC=0
  docker run --rm --entrypoint sh "registry.gitlab.com/pulsechaincom/lighthouse-pulse:$LH_VERSION" \
    -c 'test $(uname -m) != x86_64 || grep -qw adx /proc/cpuinfo' || RC=$?
  if [ "$RC" = 1 ]; then
    [ "$LH_VERSION" = v2.5.1 ] ||
      docker_fail "This CPU has no ADX instructions and needs the portable lighthouse, which is only prepared for v2.5.1. Set LIGHTHOUSE_PULSE_VERSION=v2.5.1 in deploy/.env, or LIGHTHOUSE_IMAGE to your own portable image."
    echo "This CPU has no ADX instructions: preparing the portable version of lighthouse."
    docker build -t "$PORTABLE" -f consensus/Dockerfile.portable consensus ||
      docker_fail "Preparing the portable lighthouse failed (see the messages above). Fix the problem and run setup again."
    set_env LIGHTHOUSE_IMAGE "$PORTABLE"
  elif [ "$RC" = 0 ]; then
    set_env LIGHTHOUSE_IMAGE ""
  else
    docker_fail "Could not start the consensus client's image (see the messages above). Fix the problem and run setup again."
  fi
fi

echo "Starting StakeScreener Lite RPC: mode=${MODE} consensus=${CL} profiles=${PROFILES}"
# Every release is published as a ready-made image, built from its tag by
# GitHub (.github/workflows/image.yml). Without it, or with --build, the image
# is built here from the source in this folder.
VERSION=$(sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' ../version.json)
IMAGE="ghcr.io/stakescreener/lite-rpc:$VERSION"
if [ "$BUILD" = 0 ] && echo "Downloading $IMAGE..." && docker pull -q "$IMAGE" >/dev/null 2>&1; then
  set_env PULSELITE_IMAGE "$IMAGE"
  UP=--no-build
else
  [ "$BUILD" = 1 ] || echo "No ready-made image for this version could be downloaded; building it here (a few minutes)."
  set_env PULSELITE_IMAGE ""
  UP=--build
fi
docker compose up -d "$UP" ||
  docker_fail "Starting the containers failed (see the messages above). Fix the problem and run setup again."

PORT=$(grep '^RPC_PORT=' .env | cut -d= -f2 | tr -d '\r')
URL="http://127.0.0.1:${PORT:-8545}"
echo
echo "Dashboard + RPC: $URL  (open it in a browser)"
if [ "$ICON" = 1 ]; then bash scripts/icon.sh || true; fi
[ "$LAN" = 1 ] && echo "From other devices: http://<this-computer's-LAN-IP>:${PORT:-8545}"
[ "$WAIT" = 0 ] && exit 0

echo "Waiting for the node to become ready (Ctrl+C to stop waiting; the node keeps running)..."
END=$(( $(date +%s) + WAIT_MINUTES * 60 ))
LAST=""
while [ "$(date +%s)" -lt "$END" ]; do
  BODY=$(curl -s --max-time 5 "$URL/ready" || true)
  if echo "$BODY" | grep -q '"ready":true'; then
    echo
    echo "READY: serving verified state and accepting transactions."
    echo "Wallet settings: RPC URL $URL | Chain ID 369 | Symbol PLS | Explorer https://scan.pulsefusion.io"
    exit 0
  fi
  MSG=$(echo "$BODY" | sed -n 's/.*"summary":"\([^"]*\)".*/\1/p')
  [ -z "$MSG" ] && MSG="starting containers..."
  if [ "$MSG" != "$LAST" ]; then echo "  [$(date +%H:%M:%S)] $MSG"; LAST="$MSG"; fi
  sleep 5
done
echo "Not ready after $WAIT_MINUTES minutes; it may still be syncing. Check $URL or 'docker compose logs -f'."
