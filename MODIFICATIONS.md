# Modifications

StakeScreener Lite RPC is based on PulseChain Lite RPC v0.9.12 by DevJuyoung
(https://gitlab.com/DevJuyoung/pulsechain-lite-rpc, commit 53fae7a), licensed under the Apache License 2.0
(see LICENSE.txt). The bundled go-pulse / go-ethereum packages in pulselite/vendor keep their own licenses
(see the COPYING files there) and are not modified.

## 0.9.12-ss.8 (29 Dec 2026)

- pulselite/internal/nap (new, with tests), pulselite/cmd/pulselite/main.go, pulselite/internal/config/config.go,
  pulselite/internal/rpcapi/eth.go, pulselite/internal/status/dashboard.html, deploy/docker-compose.yml, deploy/.env:
  --sleep-after / SLEEP_AFTER (10m, 0 = never). A small supervisor process keeps the RPC and metrics sockets open and runs the node
  as its child. The node exits when it has not been used for that long; the next request starts it again and waits for it,
  up to 2 minutes.
- deploy/consensus/lighthouse-run.sh: stops the consensus client while the node sleeps. After 15 minutes or more of sleep
  (LH_STALE_SECONDS), also of the computer itself, it starts from a fresh checkpoint.
- deploy/consensus/lighthouse-run.sh: a download from the checkpoint server that hangs is given up after 30 s
  (LH_CHECKPOINT_TIMEOUT, passed to lighthouse as its own --checkpoint-sync-url-timeout; its default is 180 s) and started
  again from the checkpoint, with twice the time at each attempt, up to 4 minutes. This does not change whether discovery is on.
- deploy/consensus/lighthouse-run.sh, deploy/docker-compose.yml, deploy/.env, deploy/scripts/setup.sh, setup.ps1: LH_BLOCKS_QUOTA
  limits lighthouse's requests for ranges of blocks (its own --self-limiter option), which all but stops the download of
  17 weeks of old blocks. If it stays 12 slots behind for 3 minutes (LH_STUCK_SLOTS), it is restarted, at most twice an hour.
- deploy/docker-compose.yml, deploy/consensus/lighthouse-run.sh, deploy/.env, setup.sh, setup.ps1: LH_DB_DIR puts the consensus
  database, now 100 to 200 MB, in memory in rpc mode. LH_DB_BUDGET_MB is 600 instead of 2000. The old database on disk is deleted
  at the first start; the saved peers stay.
- deploy/consensus/lighthouse-run.sh: the list of saved peers is written only when it changed, not every 10 seconds.
- .github/workflows/image.yml (new), deploy/scripts/setup.sh, setup.ps1, deploy/docker-compose.yml: setup downloads the image
  that GitHub builds from the version's tag, and builds it itself only when there is none or with --build / -Build.
- deploy/scripts/icon.sh, icon.ps1, open.sh, open.ps1, deploy/icon (all new): an icon that starts the node and opens the
  dashboard. On macOS a default browser that is closed is started first: with Chrome closed, its start page appeared instead of the
  dashboard. Setup and README.md say where the icon is on macOS (the Applications folder of the home folder).
- deploy/scripts/setup.ps1, README.md: setup says to click Yes when Docker Desktop asks for access to a file. On Windows 11 with
  Hyper-V it waited for that window without a word.
- pulselite/internal/status/dashboard.html, pulselite/internal/nap/asleep.html: the bottom of both pages links to stakescreener.com
  and says "built with Claude"; the credit to PulseChain Lite RPC by DevJuyoung stays, and is now on the page of a sleeping node too.
- README.md: tested on Windows 11. Sleep, icon, ready-made image, private connection from a phone, tested systems.

## 0.9.12-ss.7 (28 Dec 2026)

- deploy/consensus/lighthouse-run.sh: saving the connected consensus peers now really adds them to the saved ones (at most 64).
  The old list was read as a single line, so everything but the connected peers was lost.
- deploy/consensus/lighthouse-run.sh: a node that started without discovery slowly lost its consensus peers (12 to 5 in 23 hours).
  Discovery now comes back when the database is re-checkpointed with fewer than 10 connected peers, and when fewer than 8 peers
  (LH_LOW_PEERS) are connected for 30 minutes (LH_LOW_MINUTES).

## 0.9.12-ss.6 (27 Dec 2026)

- pulselite/internal/engineapi/api.go (with a test): in rpc mode the head is not moved back more than 8 blocks along the same
  chain when the consensus client restarts from its checkpoint (was 64, so a restart could serve older state for a moment).
- pulselite/internal/p2pnet/nodefilter.go (new, with a test), node.go: own filter for discovered nodes. enode.AsyncFilter of
  go-pulse can wait forever when it is closed; the node then did not stop and Docker killed it after a minute.
- pulselite/internal/p2pnet/bootnodes.go: 12 nodes that answer state requests with valid proofs instead of 3.
- pulselite/internal/p2pnet/backend.go, pulselite/cmd/pulselite/main.go (with tests): after a longer stop, state of the old
  stored head is not requested from peers. None of them has it any more, and the empty answers counted against good peers.
- pulselite/internal/clock (new, with tests), pulselite/internal/status/status.go, pulselite/cmd/pulselite/main.go: the dashboard,
  /ready and setup say when the computer's clock is wrong by more than 30 s and the consensus client cannot sync because of it.
- pulselite/internal/status/dashboard.html: warning that the RPC has no password next to the LAN hint.
- deploy/consensus/lighthouse-run.sh: with fewer than 10 saved consensus peers (LH_MIN_KNOWN) a start keeps discovery on
  and dials the saved peers as well. Before, one saved peer was enough to switch discovery off.
- pulselite/cmd/pulselite/main.go (with a test): stopping waits at most 15 s for the p2p part.

## 0.9.12-ss.5 (26 Dec 2026)

- pulselite/internal/status/status.go, pulselite/cmd/pulselite/main.go, deploy/consensus/lighthouse-run.sh (with tests):
  the dashboard, /ready and setup say when the consensus client cannot run on the processor (exit code 132).
- pulselite/internal/follow/follower.go, pulselite/internal/chain/chain.go (with a test): downloading older headers no
  longer moves the head back to the block it had when the download started ("Chain reorg" warnings during the first start).
- pulselite/internal/rpcapi/eth.go (with tests): eth_getBlockByNumber/ByHash return the transaction hashes of blocks older than
  the logs window too (the body is downloaded and verified on demand); a revert without data has error code 3 and data "0x"
  in eth_call and eth_estimateGas, as in go-pulse.
- pulselite/internal/p2pnet/bootnodes.go: a third node that answers state requests.
- pulselite/internal/status/status.go: an old head right after the start is "catching up", not "Not working".
- deploy/docker-compose.yml, deploy/.env: P2P_BIND closes the p2p ports to other nodes. Empty = open, as before.
- README.md: P2P_BIND, block explorer in wallets that already have PulseChain, Docker Desktop on Windows, computer clock.

## 0.9.12-ss.4 (26 Dec 2026)

- deploy/consensus/Dockerfile.portable (new), deploy/scripts/setup.sh, setup.ps1, deploy/docker-compose.yml, deploy/.env:
  on x86-64 CPUs without the ADX instructions, setup builds a local image with the portable program of the official
  lighthouse-pulse v2.5.1 release (checked by SHA-256). The published image crashes there with exit code 132, which
  neither the script nor the dashboard showed.
- deploy/consensus/lighthouse-run.sh: the log explains exit code 132.
- deploy/scripts/require-docker.sh: on Linux, missing permission for Docker is no longer reported as "Docker is not running".
- README.md: older CPUs, docker group, ports and ufw, eth/69 in the layout.

## 0.9.12-ss.3 (26 Dec 2026)

- pulselite/internal/p2pnet/bootnodes.go (new, with test), pulselite/cmd/pulselite/main.go, pulselite/internal/config/config.go:
  24 more nodes for peer discovery. None of the 10 built-in PulseChain bootnodes answered over UDP, so a fresh
  installation found no peers. PULSELITE_P2P_BOOTNODES / --p2p.bootnodes still replaces all built-in lists.
- pulselite/internal/p2pnet/goodpeers.go, node.go, bootnodes.go (with tests): 2 nodes that answered state requests
  with valid proofs are dialled directly on start while fewer than 4 state peers are remembered in good-peers.txt.
  Most peers advertise state but never answer, so discovery alone left a fresh installation without readable state.
- deploy/scripts/*.sh are executable, so `./scripts/setup.sh` works as described in the README.
- deploy/scripts/require-docker.sh: `started = ""` is now `started=""`. On macOS the script stopped with
  "started: command not found" instead of starting Docker Desktop.
- README.md: how to take over your own settings from another folder.

## 0.9.12-ss.2 (26 Dec 2026)

- README.md: how to get the code, warning for users of the original, tested systems, link to Issues, layout.
- deploy/dashboard.png: a real screenshot. The one in 0.9.12-ss.1 showed the new design with sample data.
- Suggested block explorer is FusionScan (https://scan.pulsefusion.io) instead of https://scan.pulsechain.com:
  dashboard.html, setup.sh, setup.ps1, README.md. Only a link and a wallet setting; the node does not contact it.

## 0.9.12-ss.1 (26 Dec 2026)

State overrides
- pulselite/internal/exec/override.go (new): state override set (balance, nonce, code, state, stateDiff).
- pulselite/internal/exec/call.go: eth_call and eth_estimateGas apply the overrides to the call's own StateDB.
- pulselite/internal/rpcapi/eth.go: overrides are decoded and validated instead of refused. Block overrides and
  movePrecompileToAddress are still refused with a clear error.
- Tests: override_test.go (new), call_test.go, edge_test.go, exec_test.go.

Name and logo
- logo.svg (new), version.json, README.md, deploy/dashboard.png.
- pulselite/internal/status/dashboard.html and its tests: name, logo, icon, link to the original project.
- deploy/docker-compose.yml, deploy/scripts/setup.sh, deploy/scripts/setup.ps1: name in comments and messages.

Service, volume, image and setting names (pulselite, PULSELITE_*) are unchanged, so existing data and
configuration keep working.
