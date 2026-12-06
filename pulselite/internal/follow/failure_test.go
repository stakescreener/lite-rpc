package follow

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/pulsechainlite/pulselite/internal/testutil"
)

// A failed header backfill does not stop the bodies of linked blocks.
func TestTickFillsBodiesAfterFailedBackfill(t *testing.T) {
	f, tc, hist, bn := newFollower(t, 3)
	head := tc.Blocks[2]
	bn.set(func(b *fakeBeaconNode) { b.refs["head"] = head.Header() })
	hist.descErr = errors.New("no peers")
	f.tick(context.Background())
	if low := f.Chain.LowestCanonical(); low != 3 {
		t.Fatalf("lowest canonical = %d, want 3", low)
	}
	if f.Chain.Body(head.Hash()) == nil || !f.Chain.HasReceipts(head.Hash()) {
		t.Fatal("body or receipts of the head missing")
	}
}

// oneHeader answers every batch with its first header only.
type oneHeader struct{ *fakeHistory }

func (h oneHeader) HeadersDescending(ctx context.Context, from, count uint64) ([]*types.Header, error) {
	return h.fakeHistory.HeadersDescending(ctx, from, 1)
}

// One call makes at most 20 requests; the next call continues from there.
func TestBackfillHeadersRoundLimit(t *testing.T) {
	f, tc, hist, _ := newFollower(t, 25)
	f.History = oneHeader{hist}
	head := tc.Blocks[24].Header()
	f.Chain.AddHeader(head)
	if _, err := f.Chain.SetHead(head.Hash()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []uint64{5, 0} {
		if err := f.backfillHeaders(context.Background()); err != nil {
			t.Fatal(err)
		}
		if low := f.Chain.LowestCanonical(); low != want {
			t.Fatalf("lowest canonical = %d, want %d", low, want)
		}
	}
}

// Filling stops at a number without a canonical block.
func TestFillBodiesStopsAtGap(t *testing.T) {
	f, tc, hist, _ := newFollower(t, 3)
	head := types.CopyHeader(tc.Blocks[2].Header())
	head.ParentHash = tc.Blocks[0].Hash() // skips block 2
	head.Number = big.NewInt(3)
	f.Chain.AddHeader(tc.Blocks[0].Header())
	f.Chain.AddHeader(head)
	if _, err := f.Chain.SetHead(head.Hash()); err != nil {
		t.Fatal(err)
	}
	f.fillBodies(context.Background(), 64)
	if b, r := hist.counts(); b != 1 || r != 1 {
		t.Fatalf("fetched %d bodies and %d receipts, want only the head's", b, r)
	}
}

func TestFetchReceiptsNotStored(t *testing.T) {
	f, tc, _, _ := newFollower(t, 1)
	b := tc.Blocks[0]
	f.Chain.AddBlock(b)
	if err := f.Chain.Close(); err != nil {
		t.Fatal(err)
	}
	if rs, err := f.FetchReceipts(context.Background(), b.Hash()); err == nil || rs != nil {
		t.Fatalf("receipts = %v, %v, want a write error", rs, err)
	}
}

// Receipts that arrive another way before the first attempt are not fetched.
func TestFetchReceiptsAsyncAlreadyStored(t *testing.T) {
	t.Parallel() // waits two seconds for the first attempt
	f, tc, hist, _ := newFollower(t, 1)
	b := tc.Blocks[0]
	f.Chain.AddBlock(b)
	f.FetchReceiptsAsync(b.Hash())
	if err := f.Chain.SetReceipts(b.Hash(), tc.Receipts[0]); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, busy := f.inflight.Load(b.Hash()); !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fetch still in flight")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, r := hist.counts(); r != 0 {
		t.Fatalf("%d receipt fetches, want none", r)
	}
}

func TestRPCHistoryCancelled(t *testing.T) {
	r, _ := rpcHistory(t, testutil.NewChain(1))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h := &types.Header{Number: big.NewInt(1)}
	if got, err := r.HeaderByHash(ctx, h.Hash()); err == nil {
		t.Fatalf("header = %v, want an error", got)
	}
	if got, err := r.BlockReceipts(ctx, h); err == nil {
		t.Fatalf("receipts = %v, want an error", got)
	}
}
