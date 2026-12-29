#!/bin/sh
# Runs lighthouse-pulse's beacon node with a bounded database.
#
# lighthouse keeps every block since its checkpoint plus a ~17-week
# historical backfill (several GB, and some 80 GB of disk writes per day while
# it runs), and this release cannot disable the backfill. LH_BLOCKS_QUOTA
# all but stops it: it limits how many blocks per peer and time lighthouse
# requests by range ("N/SECONDS", empty = no limit). N is enough to catch up
# after a start; the backfill uses up what is left of the first few peers and
# then waits. New blocks arrive by gossip and are not affected.
# An RPC node needs none of the old blocks, so with
#   LH_FRESH_START=true  every start begins from a fresh checkpoint sync
#   LH_DB_BUDGET_MB=N    the database is re-checkpointed whenever it
#                        outgrows N MB (checked every LH_CHECK_SECONDS)
# Both are off (0/false) for the experimental validator modes.
# LH_DB_DIR is where the database is. Without the old blocks it stays at some
# 100 to 200 MB, but lighthouse still writes about 30 GB a day to it (its whole
# state every 5 minutes), and every start makes a new one anyway. In rpc mode it
# is therefore in memory (a tmpfs, see docker-compose.yml).
#
# lighthouse-pulse v2.5.1 panics on some discv5 records circulating on the
# network, which shuts the beacon node down. The addresses of connected
# outbound peers are saved every 10 s; when lighthouse exits on its own it is
# restarted here on its existing database (no re-checkpoint) with discovery
# disabled, dialing those peers. Once fewer than LH_MIN_PEERS remain, it is
# restarted with discovery on to find new ones. A normal start with fewer than
# LH_MIN_KNOWN saved peers dials them and keeps discovery on, so the node does
# not depend on two or three addresses. Without discovery the peers only get
# fewer over the hours, so fewer than LH_LOW_PEERS for LH_LOW_MINUTES also
# brings discovery back.
#
# While the file "asleep" exists (pulselite creates it when nobody uses the
# node, see SLEEP_AFTER) lighthouse is stopped. After a long sleep, also one of
# the computer itself, it is restarted: there is more to catch up with than the
# quota allows, and a fresh checkpoint is faster than many missing blocks. It is
# also restarted, at most twice an hour, when it stays LH_STUCK_SLOTS behind for
# 3 minutes: a catch-up request can end up waiting behind the backfill's.
#
# A download from the checkpoint server sometimes hangs. Each one gets
# LH_CHECKPOINT_TIMEOUT seconds; then lighthouse gives up and is started again,
# with twice the time (at most 4 minutes) in case the connection is just slow.
set -u

DATADIR=/blockchain/consensus/lighthouse
PEERS=$DATADIR/known-peers.txt
# Exists while lighthouse cannot run on this CPU; pulselite shows it on the dashboard.
BADCPU=/blockchain/consensus/unsupported-cpu
rm -f "$BADCPU"
ASLEEP=/blockchain/consensus/asleep
QUOTA=${LH_BLOCKS_QUOTA:-}
STALE=${LH_STALE_SECONDS:-900}
STUCK_SLOTS=${LH_STUCK_SLOTS:-12}
CP_TIMEOUT=${LH_CHECKPOINT_TIMEOUT:-30}
CP_TIMEOUT_MAX=240
DB=${LH_DB_DIR:-$DATADIR}
FRESH=${LH_FRESH_START:-false}
BUDGET_MB=${LH_DB_BUDGET_MB:-0}
CHECK=${LH_CHECK_SECONDS:-300}
MIN_PEERS=${LH_MIN_PEERS:-3}
MIN_KNOWN=${LH_MIN_KNOWN:-10}
LOW_PEERS=${LH_LOW_PEERS:-8}
LOW_MINUTES=${LH_LOW_MINUTES:-30}

# api PATH prints the body of GET http://127.0.0.1:3500PATH (the image has no
# curl or wget).
api() {
  perl -MIO::Socket::INET -e '
    alarm 10;
    my $s = IO::Socket::INET->new(PeerAddr => "127.0.0.1:3500", Timeout => 5) or exit 1;
    print $s "GET $ARGV[0] HTTP/1.0\r\nHost: localhost\r\n\r\n";
    local $/; my $r = <$s> // ""; $r =~ s/^.*?\r\n\r\n//s; print $r;' "$1" 2>/dev/null
}

# save_peers merges the connected outbound peers into $PEERS (newest first,
# at most 64; "<peer id> <multiaddr>" per line). The file is left unchanged
# when no peer is connected.
save_peers() {
  api "/eth/v1/node/peers?state=connected&direction=outbound" | perl -e '
    my $f = shift; my $j = do { local $/; <STDIN> } // "";
    my (@out, %seen);
    while ($j =~ /\{[^{}]*\}/g) {
      my $o = $&;
      my ($id) = $o =~ /"peer_id":"([^"]+)"/;
      my ($a) = $o =~ /"last_seen_p2p_address":"([^"]+)"/;
      next unless $id && $a && !$seen{$id}++;
      $a .= "/p2p/$id" unless $a =~ m{/p2p/};
      push @out, "$id $a";
    }
    exit 0 unless @out;
    my @old;
    if (open my $in, "<", $f) {
      while (<$in>) { chomp; push @old, $_; my ($id) = split / /; push @out, $_ if $id && !$seen{$id}++ }
    }
    splice @out, 64 if @out > 64;
    exit 0 if join("\n", sort @out) eq join("\n", sort @old);
    open my $w, ">", "$f.tmp" or exit 1;
    print $w "$_\n" for @out;
    close $w; rename "$f.tmp", $f;' "$PEERS"
}

peer_count() {
  api /eth/v1/node/peer_count | sed -n 's/.*"connected":"\([0-9]*\)".*/\1/p'
}

behind() {
  api /eth/v1/node/syncing | sed -n 's/.*"sync_distance":"\([0-9]*\)".*/\1/p'
}

mkdir -p "$DATADIR"
if [ "$DB" != "$DATADIR" ] && [ "$FRESH" = true ]; then
  # The database of an earlier version, up to 2 GB.
  rm -rf "$DATADIR/beacon/chain_db" "$DATADIR/beacon/freezer_db" "$DATADIR/beacon/blobs_db"
fi

unstuck=0
cp_timeout=$CP_TIMEOUT
purge=""
[ "$FRESH" = true ] && purge="--purge-db"
discovery=on
[ -s "$PEERS" ] && [ "$(wc -l < "$PEERS")" -ge "$MIN_KNOWN" ] && discovery=off
pid=""
trap '[ -n "$pid" ] && kill -TERM "$pid" 2>/dev/null; [ -n "$pid" ] && wait "$pid"; exit 0' TERM INT

while :; do
  if [ -e "$ASLEEP" ]; then
    echo "lighthouse-run: asleep until the node is used again"
    since=$(date +%s)
    while [ -e "$ASLEEP" ]; do
      sleep 1 &
      wait $!
      # Too old to go on with: free its memory.
      if [ "$DB" != "$DATADIR" ] && [ "$FRESH" = true ] && [ $(($(date +%s) - since)) -ge "$STALE" ]; then
        rm -rf "$DB/beacon/chain_db" "$DB/beacon/freezer_db" "$DB/beacon/blobs_db"
      fi
    done
    slept=$(($(date +%s) - since))
    echo "lighthouse-run: waking up after $slept s"
    [ "$FRESH" = true ] && [ "$slept" -ge "$STALE" ] && purge="--purge-db"
  fi
  [ -n "$purge" ] && echo "lighthouse-run: starting from a fresh checkpoint sync (--purge-db)"
  disc=""
  if [ -s "$PEERS" ]; then
    disc="--libp2p-addresses=$(cut -d' ' -f2 "$PEERS" | paste -sd, -)"
    [ "$discovery" = off ] && disc="--disable-discovery $disc"
    echo "lighthouse-run: discovery $discovery, dialing $(wc -l < "$PEERS") known peers"
  fi
  # Set while lighthouse gets its checkpoint, until its API answers.
  loading=""
  [ -n "$purge" ] && loading=$cp_timeout
  started=$(date +%s)
  # shellcheck disable=SC2086 # word lists
  lighthouse bn \
    --network=pulsechain \
    --datadir="$DB" \
    --execution-endpoint=http://execution:8551 \
    --execution-jwt=/blockchain/jwt.hex \
    --checkpoint-sync-url=https://checkpoint.pulsechain.com \
    ${loading:+--checkpoint-sync-url-timeout=$loading} \
    --http --http-address=0.0.0.0 --http-port=3500 \
    --port=13000 \
    --target-peers="${CL_TARGET_PEERS:-50}" \
    --prune-payloads=true \
    --logfile-max-number=0 \
    --suggested-fee-recipient="${FEE_RECIPIENT:-0x0000000000000000000000000000000000000000}" \
    ${QUOTA:+--self-limiter beacon_blocks_by_range:$QUOTA} \
    $purge $disc ${LIGHTHOUSE_EXTRA_FLAGS:-} &
  pid=$!
  purge=""
  over=""
  refresh=""
  waited=0
  up=0
  low=0
  nap=""
  gap=0
  hung=0
  stuck=0
  last=$(date +%s)
  while kill -0 "$pid" 2>/dev/null; do
    for _ in 1 2 3 4 5; do
      sleep 2 &
      wait $!
      [ -e "$ASLEEP" ] && nap=1 && break
      if [ -n "$loading" ]; then
        kill -0 "$pid" 2>/dev/null || break 2
        if [ -n "$(api /eth/v1/node/version)" ]; then
          loading=""
          cp_timeout=$CP_TIMEOUT
        fi
      fi
    done
    now=$(date +%s)
    gap=$((now - last))
    last=$now
    if [ -n "$nap" ] || [ "$gap" -ge "$STALE" ]; then
      [ -n "$nap" ] || echo "lighthouse-run: the computer slept for $gap s; restarting"
      save_peers
      kill -TERM "$pid"
      wait "$pid"
      break
    fi
    if [ -n "$loading" ]; then
      # lighthouse makes up to three downloads and ends by itself when one
      # takes too long. This is for a start that hangs elsewhere.
      hung=$((hung + 10))
      [ "$hung" -lt $((3 * loading + 180)) ] && continue
      kill -TERM "$pid"
      break
    fi
    waited=$((waited + 10))
    up=$((up + 10))
    save_peers
    if [ -n "$QUOTA" ] && [ $((up % 60)) -eq 0 ]; then
      d=$(behind)
      if [ "${d:-0}" -ge "$STUCK_SLOTS" ]; then stuck=$((stuck + 1)); else stuck=0; fi
      if [ "$stuck" -ge 4 ] && [ $((now - unstuck)) -ge 1800 ]; then
        echo "lighthouse-run: still $d slots behind; restarting"
        unstuck=$now
        kill -TERM "$pid"
        wait "$pid"
        nap=1
        break
      fi
    fi
    if [ "$discovery" = off ] && [ "$up" -ge 120 ] && [ $((up % 60)) -eq 0 ]; then
      n=$(peer_count)
      if [ "${n:-0}" -lt "$LOW_PEERS" ]; then low=$((low + 1)); else low=0; fi
      if [ "${n:-0}" -lt "$MIN_PEERS" ] || [ "$low" -ge "$LOW_MINUTES" ]; then
        echo "lighthouse-run: ${n:-0} peers left; restarting with discovery to find more"
        kill -TERM "$pid"
        wait "$pid"
        refresh=1
        break
      fi
    fi
    [ "$waited" -ge "$CHECK" ] || continue
    waited=0
    [ "$BUDGET_MB" -gt 0 ] 2>/dev/null || continue
    used=$(du -sm "$DB/beacon" 2>/dev/null | cut -f1)
    if [ "${used:-0}" -gt "$BUDGET_MB" ]; then
      echo "lighthouse-run: database ${used} MB exceeds LH_DB_BUDGET_MB=${BUDGET_MB}; restarting from a fresh checkpoint"
      # Saved addresses may be gone; only connected peers count here.
      n=$(peer_count)
      kill -TERM "$pid"
      wait "$pid"
      over=1
      break
    fi
  done
  if [ -n "$nap" ]; then
    # What a stopped checkpoint sync left behind is no database to go on with.
    [ -n "$loading" ] && purge="--purge-db"
    continue
  fi
  if [ "$gap" -ge "$STALE" ]; then
    [ "$FRESH" = true ] && purge="--purge-db"
    continue
  fi
  if [ -n "$over" ]; then
    purge="--purge-db"
    [ "${n:-0}" -ge "$MIN_KNOWN" ] || discovery=on
    continue
  fi
  if [ -n "$refresh" ]; then
    discovery=on
    continue
  fi
  wait "$pid"
  rc=$?
  if [ -n "$loading" ] && [ "$rc" != 132 ]; then
    rm -f "$BADCPU"
    purge="--purge-db"
    took=$(($(date +%s) - started))
    if [ "$took" -ge "$loading" ]; then
      cp_timeout=$((loading * 2))
      [ "$cp_timeout" -le "$CP_TIMEOUT_MAX" ] || cp_timeout=$CP_TIMEOUT_MAX
      echo "lighthouse-run: no checkpoint after $took s (code $rc); trying again, up to $cp_timeout s for each download"
    else
      echo "lighthouse-run: lighthouse exited (code $rc) before it had a checkpoint; trying again"
      sleep 5 &
      wait $!
    fi
    continue
  fi
  discovery=on
  [ -s "$PEERS" ] && discovery=off
  if [ "$rc" = 132 ]; then
    echo "lighthouse-run: this CPU cannot run this lighthouse build (illegal instruction); run the setup script again to get the portable one"
    mkdir -p "${BADCPU%/*}" && : > "$BADCPU"
  else
    rm -f "$BADCPU"
  fi
  echo "lighthouse-run: lighthouse exited (code $rc); restarting on the existing database"
  sleep 5 &
  wait $!
done
