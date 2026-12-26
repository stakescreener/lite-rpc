package follow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/pulsechainlite/pulselite/internal/chain"
	"github.com/pulsechainlite/pulselite/internal/testutil"
)

// fakeHistory serves a generated chain; any method can be made to fail.
type fakeHistory struct {
	tc *testutil.Chain

	mu          sync.Mutex
	headerErr   error
	forgeHeader bool
	descErr     error
	descFork    []*types.Header // returned once instead of the canonical batch
	bodyErr     error
	receiptErr  error
	descCalls   [][2]uint64
	bodies      int
	receipts    int
}

func (f *fakeHistory) byNumber(n uint64) *types.Block {
	if n == 0 {
		return f.tc.Genesis
	}
	return f.tc.Blocks[n-1]
}

func (f *fakeHistory) HeaderByHash(_ context.Context, h common.Hash) (*types.Header, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.headerErr != nil {
		return nil, f.headerErr
	}
	hdr := f.tc.Header(h)
	if hdr == nil {
		return nil, errors.New("unknown header")
	}
	if f.forgeHeader {
		hdr = types.CopyHeader(hdr)
		hdr.Extra = []byte("forged")
	}
	return hdr, nil
}

func (f *fakeHistory) HeadersDescending(_ context.Context, from, count uint64) ([]*types.Header, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.descCalls = append(f.descCalls, [2]uint64{from, count})
	if f.descErr != nil {
		return nil, f.descErr
	}
	if f.descFork != nil {
		hs := f.descFork
		f.descFork = nil
		return hs, nil
	}
	var out []*types.Header
	for i := uint64(0); i < count; i++ {
		out = append(out, f.byNumber(from-i).Header())
	}
	return out, nil
}

func (f *fakeHistory) Body(_ context.Context, h *types.Header) (*types.Body, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.bodyErr != nil {
		return nil, f.bodyErr
	}
	f.bodies++
	return f.byNumber(h.Number.Uint64()).Body(), nil
}

func (f *fakeHistory) BlockReceipts(_ context.Context, h *types.Header) (types.Receipts, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.receiptErr != nil {
		return nil, f.receiptErr
	}
	f.receipts++
	if h.Number.Sign() == 0 {
		return types.Receipts{}, nil
	}
	return f.tc.Receipts[h.Number.Uint64()-1], nil
}

func (f *fakeHistory) counts() (bodies, receipts int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies, f.receipts
}

// fakeBeaconNode serves blinded blocks and the sync status.
type fakeBeaconNode struct {
	mu       sync.Mutex
	refs     map[string]*types.Header // "head", "finalized"
	slot     uint64
	distance uint64
	status   int
	body     string // raw body instead of a block
}

func (b *fakeBeaconNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.status != 0 {
		w.WriteHeader(b.status)
		return
	}
	switch r.URL.Path {
	case "/eth/v1/node/syncing":
		fmt.Fprintf(w, `{"data":{"head_slot":"%d","sync_distance":"%d","is_syncing":%v,"is_optimistic":true}}`, b.slot, b.distance, b.distance > 2)
		return
	case "/eth/v1/node/peer_count":
		fmt.Fprint(w, `{"data":{"connected":"25"}}`)
		return
	}
	if b.body != "" {
		fmt.Fprint(w, b.body)
		return
	}
	id := r.URL.Path[len("/eth/v1/beacon/blinded_blocks/"):]
	h := b.refs[id]
	if h == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"message": map[string]any{
		"slot": strconv.FormatUint(b.slot, 10),
		"body": map[string]any{"execution_payload_header": map[string]any{
			"block_hash": h.Hash(), "block_number": h.Number.String(), "state_root": h.Root,
		}},
	}}})
}

func (b *fakeBeaconNode) set(fn func(*fakeBeaconNode)) {
	b.mu.Lock()
	fn(b)
	b.mu.Unlock()
}

func newChain(t *testing.T, tc *testutil.Chain, logs uint64) *chain.Chain {
	t.Helper()
	ch, err := chain.Open("", tc.Config, chain.Windows{Headers: 8192, Logs: logs, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	return ch
}

func newFollower(t *testing.T, blocks int) (*Follower, *testutil.Chain, *fakeHistory, *fakeBeaconNode) {
	t.Helper()
	tc := testutil.NewChain(blocks)
	hist := &fakeHistory{tc: tc}
	bn := &fakeBeaconNode{refs: map[string]*types.Header{}, slot: 1000}
	srv := httptest.NewServer(bn)
	t.Cleanup(srv.Close)
	f := &Follower{
		Beacon: NewBeaconClient(srv.URL), Chain: newChain(t, tc, 1024), History: hist,
		HeadersWindow: 8192, LogsWindow: 1024, Interval: 10 * time.Millisecond,
	}
	return f, tc, hist, bn
}

func TestTickBootstrapsHeadAndBackfills(t *testing.T) {
	f, tc, hist, bn := newFollower(t, 6)
	head, fin := tc.Blocks[5].Header(), tc.Blocks[2].Header()
	bn.set(func(b *fakeBeaconNode) { b.refs["head"], b.refs["finalized"] = head, fin })
	var network atomic.Uint64
	f.OnNetworkHead = func(n uint64) { network.Store(n) }

	f.tick(context.Background())
	if got := f.Chain.Head(); got == nil || got.Hash() != head.Hash() {
		t.Fatalf("head = %v, want block 6", got)
	}
	if got := f.Chain.Finalized(); got == nil || got.Hash() != fin.Hash() {
		t.Fatalf("finalized = %v, want block 3", got)
	}
	if network.Load() != 6 {
		t.Fatalf("network head = %d, want 6", network.Load())
	}
	// Headers down to genesis, then bodies and receipts of all six blocks.
	if low := f.Chain.LowestCanonical(); low != 0 {
		t.Fatalf("lowest canonical = %d, want 0", low)
	}
	if len(hist.descCalls) != 1 || hist.descCalls[0] != [2]uint64{5, 6} {
		t.Fatalf("descending calls = %v, want [[5 6]]", hist.descCalls)
	}
	for n := uint64(1); n <= 6; n++ {
		hash, _ := f.Chain.CanonicalHash(n)
		if f.Chain.Body(hash) == nil || !f.Chain.HasReceipts(hash) {
			t.Fatalf("block %d: body or receipts missing", n)
		}
	}
	if b, r := hist.counts(); b != 7 || r != 7 { // genesis included
		t.Fatalf("fetched %d bodies, %d receipts; want 7 and 7", b, r)
	}

	// A syncing beacon node adds its distance to the estimate.
	bn.set(func(b *fakeBeaconNode) { b.distance = 10 })
	f.tick(context.Background())
	if network.Load() != 16 {
		t.Fatalf("network head = %d, want 16", network.Load())
	}
}

func TestTickRejectsForgedHead(t *testing.T) {
	f, tc, hist, bn := newFollower(t, 3)
	bn.set(func(b *fakeBeaconNode) {
		b.refs["head"], b.refs["finalized"] = tc.Blocks[2].Header(), tc.Blocks[1].Header()
	})
	hist.forgeHeader = true
	f.tick(context.Background())
	if f.Chain.Head() != nil || f.Chain.Finalized() != nil {
		t.Fatal("forged header adopted")
	}
	if err := f.adopt(context.Background(), tc.Blocks[2].Hash()); err == nil || err.Error() != "header hash mismatch" {
		t.Fatalf("adopt err = %v, want header hash mismatch", err)
	}
	hist.forgeHeader = false
	hist.headerErr = errors.New("no peers")
	if err := f.adopt(context.Background(), tc.Blocks[2].Hash()); err == nil || err.Error() != "no peers" {
		t.Fatalf("adopt err = %v, want no peers", err)
	}
	// A header already in the window is not fetched again.
	f.Chain.AddHeader(tc.Blocks[2].Header())
	if err := f.adopt(context.Background(), tc.Blocks[2].Hash()); err != nil {
		t.Fatalf("adopt of a known header: %v", err)
	}
}

func TestTickWithoutBeaconHead(t *testing.T) {
	f, tc, hist, bn := newFollower(t, 3)
	bn.set(func(b *fakeBeaconNode) { b.status = http.StatusServiceUnavailable })
	f.OnNetworkHead = func(uint64) { t.Fatal("network head reported without a beacon head") }
	f.tick(context.Background())
	if f.Chain.Head() != nil || len(hist.descCalls) != 0 {
		t.Fatal("follower acted without a beacon head")
	}

	// Without a beacon client the existing head is still backfilled.
	f.Beacon = nil
	f.Chain.AddHeader(tc.Blocks[2].Header())
	if _, err := f.Chain.SetHead(tc.Blocks[2].Hash()); err != nil {
		t.Fatal(err)
	}
	f.tick(context.Background())
	if f.Chain.LowestCanonical() != 0 {
		t.Fatalf("lowest canonical = %d, want 0", f.Chain.LowestCanonical())
	}
}

func TestFinalizedOnlyMovesForward(t *testing.T) {
	f, tc, _, bn := newFollower(t, 4)
	bn.set(func(b *fakeBeaconNode) {
		b.refs["head"], b.refs["finalized"] = tc.Blocks[3].Header(), tc.Blocks[2].Header()
	})
	f.tick(context.Background())
	bn.set(func(b *fakeBeaconNode) { b.refs["finalized"] = tc.Blocks[0].Header() })
	f.tick(context.Background())
	if got := f.Chain.Finalized(); got.Number.Uint64() != 3 {
		t.Fatalf("finalized = %d, want 3", got.Number)
	}
	// The consensus client's finalized block is followed even where the
	// local canonical chain disagrees (that is logged as an error).
	side := tc.Fork(tc.Blocks[1], 2, 9)
	bn.set(func(b *fakeBeaconNode) { b.refs["finalized"] = side[1].Header() })
	f.tick(context.Background())
	if got := f.Chain.Finalized(); got.Hash() != side[1].Hash() {
		t.Fatalf("finalized = %x, want the beacon's block %x", got.Hash(), side[1].Hash())
	}
}

func TestBackfillHeaders(t *testing.T) {
	f, tc, hist, _ := newFollower(t, 10)
	f.HeadersWindow = 4
	head := tc.Blocks[9].Header()
	f.Chain.AddHeader(head)
	if _, err := f.Chain.SetHead(head.Hash()); err != nil {
		t.Fatal(err)
	}
	if err := f.backfillHeaders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if low := f.Chain.LowestCanonical(); low != 6 {
		t.Fatalf("lowest canonical = %d, want 6", low)
	}
	if len(hist.descCalls) != 1 || hist.descCalls[0] != [2]uint64{9, 4} {
		t.Fatalf("descending calls = %v, want [[9 4]]", hist.descCalls)
	}
	// Inside the window nothing more is fetched.
	if err := f.backfillHeaders(context.Background()); err != nil || len(hist.descCalls) != 1 {
		t.Fatalf("second backfill: %v, %d calls", err, len(hist.descCalls))
	}

	f.HeadersWindow = 8
	hist.descErr = errors.New("no peers")
	if err := f.backfillHeaders(context.Background()); err == nil || err.Error() != "no peers" {
		t.Fatalf("err = %v, want no peers", err)
	}
}

// advancing makes the consensus client's next head arrive during a backfill.
type advancing struct {
	*fakeHistory
	advance func()
}

func (a advancing) HeadersDescending(ctx context.Context, from, count uint64) ([]*types.Header, error) {
	a.advance()
	return a.fakeHistory.HeadersDescending(ctx, from, count)
}

// A backfill never moves the head back to where it was when it started.
func TestBackfillKeepsNewerHead(t *testing.T) {
	f, tc, hist, _ := newFollower(t, 10)
	setHead := func(b *types.Block) {
		f.Chain.AddHeader(b.Header())
		if _, err := f.Chain.SetHead(b.Hash()); err != nil {
			t.Fatal(err)
		}
	}
	setHead(tc.Blocks[7])
	f.History = advancing{hist, func() { setHead(tc.Blocks[8]); setHead(tc.Blocks[9]) }}
	if err := f.backfillHeaders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := f.Chain.Head().Number.Uint64(); n != 10 {
		t.Fatalf("head moved back to %d, want 10", n)
	}
	if low := f.Chain.LowestCanonical(); low != 0 {
		t.Fatalf("lowest canonical = %d, want 0", low)
	}
}

func TestBackfillHeadersAdoptsParentWhenBatchDoesNotLink(t *testing.T) {
	f, tc, hist, _ := newFollower(t, 6)
	head := tc.Blocks[5].Header()
	f.Chain.AddHeader(head)
	if _, err := f.Chain.SetHead(head.Hash()); err != nil {
		t.Fatal(err)
	}
	// The first batch comes from another chain.
	hist.descFork = []*types.Header{tc.Fork(tc.Blocks[3], 1, 5)[0].Header()}
	if err := f.backfillHeaders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if low := f.Chain.LowestCanonical(); low != 0 {
		t.Fatalf("lowest canonical = %d, want 0", low)
	}
	if f.Chain.Header(tc.Blocks[4].Hash()) == nil {
		t.Fatal("parent of the head not adopted by hash")
	}

	hist.descFork = []*types.Header{tc.Fork(tc.Blocks[3], 1, 6)[0].Header()}
	hist.headerErr = errors.New("no peers")
	f2 := &Follower{Chain: newChain(t, tc, 1024), History: hist, HeadersWindow: 8192}
	f2.Chain.AddHeader(head)
	if _, err := f2.Chain.SetHead(head.Hash()); err != nil {
		t.Fatal(err)
	}
	if err := f2.backfillHeaders(context.Background()); err == nil || err.Error() != "no peers" {
		t.Fatalf("err = %v, want no peers", err)
	}
}

func TestFillBodiesStopsAtFailure(t *testing.T) {
	f, tc, hist, _ := newFollower(t, 4)
	ch := f.Chain
	ch.AddHeader(tc.Genesis.Header())
	for _, b := range tc.Blocks {
		ch.AddHeader(b.Header())
	}
	if _, err := ch.SetHead(tc.Blocks[3].Hash()); err != nil {
		t.Fatal(err)
	}
	hist.bodyErr = errors.New("no peers")
	f.fillBodies(context.Background(), 64)
	if b, r := hist.counts(); b != 0 || r != 0 {
		t.Fatalf("fetched %d bodies, %d receipts after a failure", b, r)
	}
	hist.bodyErr = nil
	hist.receiptErr = errors.New("no peers")
	f.fillBodies(context.Background(), 64)
	if b, r := hist.counts(); b != 1 || r != 0 {
		t.Fatalf("fetched %d bodies, %d receipts; want the head body only", b, r)
	}
	hist.receiptErr = nil
	// The limit counts bodies and receipts fetched.
	f.fillBodies(context.Background(), 3)
	if b, r := hist.counts(); b != 2 || r != 2 {
		t.Fatalf("fetched %d bodies, %d receipts; want 2 and 2", b, r)
	}

	// Without a head there is nothing to fill.
	empty, _, h2, _ := newFollower(t, 1)
	empty.fillBodies(context.Background(), 64)
	if b, r := h2.counts(); b != 0 || r != 0 {
		t.Fatal("filled bodies without a head")
	}
}

func TestFetchBodyAndReceipts(t *testing.T) {
	f, tc, hist, _ := newFollower(t, 2)
	b := tc.Blocks[1]
	ctx := context.Background()
	if err := f.FetchBody(ctx, b.Hash()); err == nil || err.Error() != "unknown header" {
		t.Fatalf("err = %v, want unknown header", err)
	}
	if _, err := f.FetchReceipts(ctx, b.Hash()); err == nil || err.Error() != "unknown header" {
		t.Fatalf("err = %v, want unknown header", err)
	}
	f.Chain.AddHeader(b.Header())

	hist.bodyErr = errors.New("no body")
	if _, err := f.FetchReceipts(ctx, b.Hash()); err == nil || err.Error() != "no body" {
		t.Fatalf("err = %v, want no body", err)
	}
	hist.bodyErr = nil
	hist.receiptErr = errors.New("no receipts")
	if _, err := f.FetchReceipts(ctx, b.Hash()); err == nil || err.Error() != "no receipts" {
		t.Fatalf("err = %v, want no receipts", err)
	}
	if f.Chain.Body(b.Hash()) == nil {
		t.Fatal("body fetched for the receipts was not stored")
	}
	hist.receiptErr = nil
	rs, err := f.FetchReceipts(ctx, b.Hash())
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != len(tc.Receipts[1]) || rs[0].BlockHash != b.Hash() || rs[0].TxHash != b.Transactions()[0].Hash() {
		t.Fatalf("receipts = %d, first %+v", len(rs), rs[0])
	}
	if bodies, _ := hist.counts(); bodies != 1 {
		t.Fatalf("%d body fetches, want 1", bodies)
	}
}

func TestFetchReceiptsAsync(t *testing.T) {
	f, tc, hist, _ := newFollower(t, 1)
	b := tc.Blocks[0]
	f.Chain.AddHeader(b.Header())
	f.FetchReceiptsAsync(b.Hash())
	f.FetchReceiptsAsync(b.Hash()) // already in flight: ignored
	deadline := time.Now().Add(10 * time.Second)
	for !f.Chain.HasReceipts(b.Hash()) {
		if time.Now().After(deadline) {
			t.Fatal("receipts not fetched")
		}
		time.Sleep(20 * time.Millisecond)
	}
	for {
		if _, busy := f.inflight.Load(b.Hash()); !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fetch still in flight")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, r := hist.counts(); r != 1 {
		t.Fatalf("%d receipt fetches, want 1", r)
	}
}

func TestRunUntilCancelled(t *testing.T) {
	f, tc, _, bn := newFollower(t, 2)
	bn.set(func(b *fakeBeaconNode) {
		b.refs["head"], b.refs["finalized"] = tc.Blocks[1].Header(), tc.Blocks[0].Header()
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.Run(ctx)
		close(done)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for f.Chain.Head() == nil || !f.Chain.HasReceipts(tc.Blocks[0].Hash()) {
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("follower did not fill the window")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}
