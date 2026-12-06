package status

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/pulsechainlite/pulselite/internal/chain"
	"github.com/pulsechainlite/pulselite/internal/metrics"
)

// A window that starts above genesis lists only the blocks held, and state
// starts 120 blocks behind the head.
func TestSnapshotWindowAboveGenesis(t *testing.T) {
	svc, tc, _ := service(t, 1, nil, false)
	ch, err := chain.Open("", tc.Config, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	h := types.CopyHeader(tc.Blocks[0].Header())
	h.Number = big.NewInt(500)
	ch.AddHeader(h)
	if _, err := ch.SetHead(h.Hash()); err != nil {
		t.Fatal(err)
	}
	svc.Chain = ch
	snap := svc.Snapshot(context.Background())
	if len(snap.Recent) != 1 || snap.Recent[0].Number != 500 || snap.Window.StateFrom != 380 {
		t.Fatalf("recent %+v, state from %d; want block 500 and state from 380", snap.Recent, snap.Window.StateFrom)
	}
}

func TestSnapshotRates(t *testing.T) {
	svc, _, _ := service(t, 1, nil, false)
	metrics.CacheHitCur.Add(3)
	metrics.CacheMiss.Inc()
	metrics.RPCSeconds.Observe(0.5)
	hits := metrics.CacheHitCur.Value() + metrics.CacheHitPrev.Value()
	ratio := float64(hits) / float64(hits+metrics.CacheMiss.Value())
	sum, n := metrics.RPCSeconds.Values()
	snap := svc.Snapshot(context.Background())
	if snap.Verified.CacheHitRatio != ratio || ratio <= 0 || ratio >= 1 {
		t.Fatalf("cache hit ratio = %v, want %v", snap.Verified.CacheHitRatio, ratio)
	}
	if want := sum / float64(n) * 1000; snap.RPC.AvgLatencyMs != want || want <= 0 {
		t.Fatalf("average latency = %v ms, want %v", snap.RPC.AvgLatencyMs, want)
	}
}
