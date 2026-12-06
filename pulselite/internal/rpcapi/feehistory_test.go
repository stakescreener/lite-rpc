package rpcapi

import (
	"context"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/pulsechainlite/pulselite/internal/chain"
	"github.com/pulsechainlite/pulselite/internal/exec"
	"github.com/pulsechainlite/pulselite/internal/testutil"
	"github.com/pulsechainlite/pulselite/internal/verified"
)

func percentiles(n int) []float64 {
	p := make([]float64, n)
	for i := range p {
		p[i] = float64(i) * 100 / float64(n)
	}
	return p
}

func TestFeeHistoryPercentileLimit(t *testing.T) {
	const limit = 100 // geth's maxQueryLimit
	_, c := setup(t)
	ctx := context.Background()
	var fh feeHistoryResult
	if err := c.CallContext(ctx, &fh, "eth_feeHistory", "0x400", "latest", percentiles(limit)); err != nil {
		t.Fatalf("%d percentiles: %v", limit, err)
	}
	if len(fh.Reward) == 0 {
		t.Fatalf("%d percentiles: got no reward rows", limit)
	}
	if len(fh.Reward[0]) != limit {
		t.Fatalf("%d percentiles: got %d rewards per block", limit, len(fh.Reward[0]))
	}
	err := c.CallContext(ctx, &fh, "eth_feeHistory", "0x400", "latest", percentiles(limit+1))
	if err == nil || !strings.Contains(err.Error(), "over the query limit") {
		t.Fatalf("%d percentiles: want query limit error, got %v", limit+1, err)
	}
}

// Before the first forkchoiceUpdated, "latest" is the highest block from
// newPayload, but no block is canonical yet.
func TestFeeHistoryBeforeForkchoice(t *testing.T) {
	tc := testutil.NewChain(6)
	ch, err := chain.Open("", tc.Config, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	ch.AddHeader(tc.Genesis.Header())
	for i, b := range tc.Blocks {
		ch.AddBlock(b)
		ch.SetReceipts(b.Hash(), tc.Receipts[i])
	}
	src := verified.NewSource(memorydb.New(), &testutil.Backend{C: tc}, ch)
	ex := exec.New(tc.Config, src, ch, 40)
	srv := rpc.NewServer()
	srv.RegisterName("eth", NewEthAPI(&Backend{Chain: ch, Exec: ex, GasCap: 50_000_000, StateWindow: 120}))
	t.Cleanup(srv.Stop)
	c := rpc.DialInProc(srv)

	var fh feeHistoryResult
	err = c.CallContext(context.Background(), &fh, "eth_feeHistory", "0x4", "latest", []float64{50})
	if err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("want out-of-window error, got %v", err)
	}
}
