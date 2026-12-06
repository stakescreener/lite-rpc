package rpcapi

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/pulsechainlite/pulselite/internal/chain"
	"github.com/pulsechainlite/pulselite/internal/exec"
	"github.com/pulsechainlite/pulselite/internal/testutil"
)

// eth_feeHistory fetches the receipts of a block in the window that it does
// not hold yet, and fails if that fetch fails.
func TestFeeHistoryFetchesMissingReceipts(t *testing.T) {
	tc := testutil.NewChain(6)
	ch, err := chain.Open("", tc.Config, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	ch.AddHeader(tc.Genesis.Header())
	for i, b := range tc.Blocks {
		ch.AddBlock(b)
		if i < len(tc.Blocks)-1 { // the head's receipts are still on their way
			ch.SetReceipts(b.Hash(), tc.Receipts[i])
		}
	}
	head := tc.Blocks[len(tc.Blocks)-1]
	if _, err := ch.SetHead(head.Hash()); err != nil {
		t.Fatal(err)
	}
	var fetchErr error
	fetch := func(_ context.Context, hash common.Hash) (types.Receipts, error) {
		if hash != head.Hash() {
			t.Errorf("fetched receipts of %x, want only the head's", hash)
		}
		if fetchErr != nil {
			return nil, fetchErr
		}
		return tc.Receipts[len(tc.Blocks)-1], nil
	}
	srv := rpc.NewServer()
	srv.RegisterName("eth", NewEthAPI(&Backend{Chain: ch, Exec: exec.New(tc.Config, nil, ch, 40), FetchReceipts: fetch}))
	t.Cleanup(srv.Stop)
	c := rpc.DialInProc(srv)
	ctx := context.Background()

	var fh feeHistoryResult
	if err := c.CallContext(ctx, &fh, "eth_feeHistory", "0x2", "latest", []float64{50}); err != nil {
		t.Fatal(err)
	}
	for i, r := range fh.Reward {
		if r[0].ToInt().Cmp(big.NewInt(params.GWei)) != 0 { // every test transaction tips 1 gwei
			t.Fatalf("block %d of 2: reward %s, want 1 gwei", i+1, r[0].ToInt())
		}
	}

	fetchErr = errors.New("no peer has the receipts")
	if err := c.CallContext(ctx, &fh, "eth_feeHistory", "0x2", "latest", []float64{50}); err == nil {
		t.Fatal("failed receipt fetch: got rewards, want an error")
	}
}
