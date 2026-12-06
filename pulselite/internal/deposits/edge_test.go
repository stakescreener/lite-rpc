package deposits

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/pulsechainlite/pulselite/internal/chain"
)

// scriptedSource wraps fakeSource with per-test failure hooks and call
// counters.
type scriptedSource struct {
	*fakeSource
	mu          sync.Mutex
	headerCalls map[uint64]int
	// headers, if set, may replace the header batch for a call (1-based
	// per start block).
	headers      func(from, count uint64, call int, hs []*types.Header) ([]*types.Header, error)
	receiptsErr  error
	bodiesErr    error
	receiptCalls atomic.Int64
	bodyCalls    atomic.Int64
}

func newScripted(f *fakeSource) *scriptedSource {
	return &scriptedSource{fakeSource: f, headerCalls: map[uint64]int{}}
}

func (s *scriptedSource) HeadersDescending(ctx context.Context, from, count uint64) ([]*types.Header, error) {
	s.mu.Lock()
	s.headerCalls[from]++
	call := s.headerCalls[from]
	s.mu.Unlock()
	hs, err := s.fakeSource.HeadersDescending(ctx, from, count)
	if s.headers != nil && err == nil {
		return s.headers(from, count, call, hs)
	}
	return hs, err
}

func (s *scriptedSource) totalHeaderCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.headerCalls {
		n += c
	}
	return n
}

func (s *scriptedSource) ReceiptsBatch(ctx context.Context, hs []*types.Header) ([]types.Receipts, error) {
	s.receiptCalls.Add(1)
	if s.receiptsErr != nil {
		return nil, s.receiptsErr
	}
	return s.fakeSource.ReceiptsBatch(ctx, hs)
}

func (s *scriptedSource) BodiesBatch(ctx context.Context, hs []*types.Header) ([]*types.Body, error) {
	s.bodyCalls.Add(1)
	if s.bodiesErr != nil {
		return nil, s.bodiesErr
	}
	return s.fakeSource.BodiesBatch(ctx, hs)
}

type failingBatchDB struct {
	*memorydb.Database
	err error
}

func (d *failingBatchDB) NewBatch() ethdb.Batch {
	return failingBatch{Batch: d.Database.NewBatch(), err: d.err}
}

type failingBatch struct {
	ethdb.Batch
	err error
}

func (b failingBatch) Write() error { return b.err }

func newScanner(src Source, ch *chain.Chain, db ethdb.KeyValueStore) *Scanner {
	s := New(src, ch, db)
	s.Batch, s.Parallel = 7, 3
	return s
}

func wantStatus(t *testing.T, s *Scanner, low, top uint64, done bool, logs uint64) {
	t.Helper()
	gl, gt, gd, gn := s.Status()
	if gl != low || gt != top || gd != done || gn != logs {
		t.Fatalf("status low=%d top=%d done=%v logs=%d, want low=%d top=%d done=%v logs=%d",
			gl, gt, gd, gn, low, top, done, logs)
	}
}

// TestNewRestoresMeta resumes from the coverage saved in the database.
func TestNewRestoresMeta(t *testing.T) {
	DeployBlock = 1
	src, ch, _, expect := setup(t)
	db := memorydb.New()
	s := newScanner(src, ch, db)
	if err := s.step(context.Background(), ch.Finalized()); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, s, 1, 40, true, uint64(len(expect)))

	again := New(src, ch, db)
	wantStatus(t, again, 1, 40, true, uint64(len(expect)))
	logs, err := again.Query(1, 40, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != len(expect) {
		t.Fatalf("restored scanner returned %d logs, want %d", len(logs), len(expect))
	}
}

// TestNewIgnoresUndecodableMeta starts from scratch when the saved coverage
// cannot be decoded.
func TestNewIgnoresUndecodableMeta(t *testing.T) {
	DeployBlock = 1
	src, ch, _, _ := setup(t)
	db := memorydb.New()
	db.Put(keyMeta, []byte("not json"))
	s := New(src, ch, db)
	wantStatus(t, s, 0, 0, false, 0)
}

// TestExtendFollowsFinalized covers new finalized blocks above the previous
// top, and does nothing when the finalized block has not moved.
func TestExtendFollowsFinalized(t *testing.T) {
	DeployBlock = 1
	f, ch, blocks, expect := setup(t)
	src := newScripted(f)
	s := newScanner(src, ch, memorydb.New())
	if err := s.step(context.Background(), blocks[29].Header()); err != nil {
		t.Fatal(err)
	}
	var below uint64
	for n := range expect {
		if n <= 30 {
			below++
		}
	}
	wantStatus(t, s, 1, 30, true, below)
	if s.Covers(1, 31) {
		t.Fatal("covers a block above the scanned top")
	}

	if err := s.extend(context.Background(), blocks[39].Header()); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, s, 1, 40, true, uint64(len(expect)))
	if !s.Covers(1, 40) {
		t.Fatal("extended range not covered")
	}
	logs, err := s.Query(31, 40, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := uint64(len(expect)) - below; uint64(len(logs)) != want {
		t.Fatalf("found %d deposit logs in 31..40, want %d", len(logs), want)
	}

	calls := src.totalHeaderCalls()
	if err := s.extend(context.Background(), blocks[35].Header()); err != nil {
		t.Fatal(err)
	}
	if got := src.totalHeaderCalls(); got != calls {
		t.Fatalf("extend below the top fetched %d header batches", got-calls)
	}
	wantStatus(t, s, 1, 40, true, uint64(len(expect)))
}

// TestExtendFailureKeepsTop leaves the top unchanged when the new range
// cannot be fetched.
func TestExtendFailureKeepsTop(t *testing.T) {
	DeployBlock = 1
	f, ch, blocks, _ := setup(t)
	src := newScripted(f)
	s := newScanner(src, ch, memorydb.New())
	s.init(blocks[29].Header())
	src.headers = func(from, count uint64, call int, hs []*types.Header) ([]*types.Header, error) {
		return nil, errors.New("peer gone")
	}
	err := s.extend(context.Background(), blocks[39].Header())
	if err == nil || err.Error() != "peer gone" {
		t.Fatalf("extend err %v, want peer gone", err)
	}
	wantStatus(t, s, 31, 30, false, 0)
}

// TestStepAfterDoneFetchesNothing skips the historical walk once the
// deployment block is reached.
func TestStepAfterDoneFetchesNothing(t *testing.T) {
	DeployBlock = 1
	f, ch, _, expect := setup(t)
	src := newScripted(f)
	s := newScanner(src, ch, memorydb.New())
	if err := s.step(context.Background(), ch.Finalized()); err != nil {
		t.Fatal(err)
	}
	calls := src.totalHeaderCalls()
	if err := s.step(context.Background(), ch.Finalized()); err != nil {
		t.Fatal(err)
	}
	if got := src.totalHeaderCalls(); got != calls {
		t.Fatalf("finished scan fetched %d more header batches", got-calls)
	}
	wantStatus(t, s, 1, 40, true, uint64(len(expect)))
}

// TestWalkRetriesShortBatches accepts a batch after up to three short
// answers, and fails after four.
func TestWalkRetriesShortBatches(t *testing.T) {
	DeployBlock = 1
	f, ch, _, expect := setup(t)
	src := newScripted(f)
	src.headers = func(from, count uint64, call int, hs []*types.Header) ([]*types.Header, error) {
		if from == 40 && call <= 3 {
			return hs[:len(hs)-1], nil
		}
		return hs, nil
	}
	s := newScanner(src, ch, memorydb.New())
	if err := s.step(context.Background(), ch.Finalized()); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, s, 1, 40, true, uint64(len(expect)))
	src.mu.Lock()
	got := src.headerCalls[40]
	src.mu.Unlock()
	if got != 4 {
		t.Fatalf("fetched the top batch %d times, want 4", got)
	}

	src = newScripted(f)
	src.headers = func(from, count uint64, call int, hs []*types.Header) ([]*types.Header, error) {
		if from == 40 {
			return hs[:len(hs)-1], nil
		}
		return hs, nil
	}
	s = newScanner(src, ch, memorydb.New())
	err := s.step(context.Background(), ch.Finalized())
	if err == nil || err.Error() != "short header batch" {
		t.Fatalf("step err %v, want short header batch", err)
	}
	src.mu.Lock()
	got = src.headerCalls[40]
	src.mu.Unlock()
	if got != 4 {
		t.Fatalf("fetched the top batch %d times, want 4", got)
	}
	wantStatus(t, s, 41, 40, false, 0)
}

// TestWalkRejectsOutOfSequence fails on a batch whose numbers skip a block,
// even when the first header links.
func TestWalkRejectsOutOfSequence(t *testing.T) {
	DeployBlock = 1
	f, ch, blocks, _ := setup(t)
	src := newScripted(f)
	src.headers = func(from, count uint64, call int, hs []*types.Header) ([]*types.Header, error) {
		if from == 40 {
			hs[1] = blocks[37].Header()
		}
		return hs, nil
	}
	s := newScanner(src, ch, memorydb.New())
	err := s.step(context.Background(), ch.Finalized())
	if err == nil || err.Error() != "header #38 out of sequence" {
		t.Fatalf("step err %v, want header #38 out of sequence", err)
	}
	wantStatus(t, s, 41, 40, false, 0)
}

// TestWalkStopsAtGenesis plans the last batch down to block 0 when the
// deployment block is 0, and reports the missing genesis header.
func TestWalkStopsAtGenesis(t *testing.T) {
	DeployBlock = 0
	t.Cleanup(func() { DeployBlock = 1 })
	f, ch, _, _ := setup(t)
	src := newScripted(f)
	s := newScanner(src, ch, memorydb.New())
	err := s.step(context.Background(), ch.Finalized())
	if err == nil || err.Error() != "missing" {
		t.Fatalf("step err %v, want missing", err)
	}
	src.mu.Lock()
	got := src.headerCalls[5]
	src.mu.Unlock()
	// Block 0 is not served, so the final 5..0 batch fails all four tries.
	if got != 4 {
		t.Fatalf("fetched the 5..0 batch %d times, want 4", got)
	}
	low, _, done, _ := s.Status()
	if low != 6 || done {
		t.Fatalf("low=%d done=%v, want low=6 done=false", low, done)
	}
}

// TestWalkEndsAtBlockOne finishes without fetching block 0 when the
// deployment block is 0 and a batch ends at block 1.
func TestWalkEndsAtBlockOne(t *testing.T) {
	DeployBlock = 0
	t.Cleanup(func() { DeployBlock = 1 })
	f, ch, _, expect := setup(t)
	src := newScripted(f)
	s := New(src, ch, memorydb.New())
	s.Batch, s.Parallel = 8, 1
	if err := s.step(context.Background(), ch.Finalized()); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, s, 0, 40, true, uint64(len(expect)))
	if got := src.totalHeaderCalls(); got != 5 {
		t.Fatalf("fetched %d header batches, want 5", got)
	}
}

// TestWalkWaitsWhileBusy pauses the historical scan while Busy reports
// true, and resumes afterwards.
func TestWalkWaitsWhileBusy(t *testing.T) {
	DeployBlock = 1
	f, ch, _, expect := setup(t)
	src := newScripted(f)
	s := newScanner(src, ch, memorydb.New())
	var busy atomic.Int64
	s.Busy = func() bool { return busy.Add(1) <= 2 }
	if err := s.step(context.Background(), ch.Finalized()); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, s, 1, 40, true, uint64(len(expect)))
	// Two busy answers, then one idle answer per round of 3x7 blocks.
	if got := busy.Load(); got != 4 {
		t.Fatalf("Busy called %d times, want 4", got)
	}
}

// TestWalkBusyCancelled returns the context error while paused, before
// fetching anything.
func TestWalkBusyCancelled(t *testing.T) {
	DeployBlock = 1
	f, ch, _, _ := setup(t)
	src := newScripted(f)
	s := newScanner(src, ch, memorydb.New())
	s.Busy = func() bool { return true }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.step(ctx, ch.Finalized()); !errors.Is(err, context.Canceled) {
		t.Fatalf("step err %v, want %v", err, context.Canceled)
	}
	if got := src.totalHeaderCalls(); got != 0 {
		t.Fatalf("fetched %d header batches while busy", got)
	}
}

// TestExtendIgnoresBusy keeps extending while the historical scan is
// paused.
func TestExtendIgnoresBusy(t *testing.T) {
	DeployBlock = 1
	f, ch, blocks, _ := setup(t)
	s := newScanner(newScripted(f), ch, memorydb.New())
	s.Busy = func() bool { return true }
	s.init(blocks[29].Header())
	if err := s.extend(context.Background(), blocks[39].Header()); err != nil {
		t.Fatal(err)
	}
	_, top, _, _ := s.Status()
	if top != 40 {
		t.Fatalf("top %d, want 40", top)
	}
}

// TestProcessReceiptFailure fails the batch after three attempts per
// candidate block and keeps the low watermark above it.
func TestProcessReceiptFailure(t *testing.T) {
	DeployBlock = 1
	f, ch, _, expect := setup(t)
	errReceipts := errors.New("receipts unavailable")
	src := newScripted(f)
	src.receiptsErr = errReceipts
	s := newScanner(src, ch, memorydb.New())
	err := s.step(context.Background(), ch.Finalized())
	if !errors.Is(err, errReceipts) || err.Error() != "deposit receipts/bodies: receipts unavailable" {
		t.Fatalf("step err %v, want deposit receipts/bodies: %v", err, errReceipts)
	}
	// The first batch (40..34) holds one candidate, block 36.
	if !expect[36] {
		t.Fatal("fixture has no deposit in block 36")
	}
	if got := src.receiptCalls.Load(); got != 3 {
		t.Fatalf("receipt requests %d, want 3", got)
	}
	if got := src.bodyCalls.Load(); got != 0 {
		t.Fatalf("body requests %d, want 0", got)
	}
	wantStatus(t, s, 41, 40, false, 0)
}

// TestProcessBodyFailure fails the batch when bodies cannot be fetched,
// after three attempts.
func TestProcessBodyFailure(t *testing.T) {
	DeployBlock = 1
	f, ch, _, _ := setup(t)
	errBodies := errors.New("bodies unavailable")
	src := newScripted(f)
	src.bodiesErr = errBodies
	s := newScanner(src, ch, memorydb.New())
	err := s.step(context.Background(), ch.Finalized())
	if !errors.Is(err, errBodies) || err.Error() != "deposit receipts/bodies: bodies unavailable" {
		t.Fatalf("step err %v, want deposit receipts/bodies: %v", err, errBodies)
	}
	if r, b := src.receiptCalls.Load(), src.bodyCalls.Load(); r != 3 || b != 3 {
		t.Fatalf("receipt/body requests %d/%d, want 3/3", r, b)
	}
}

// TestProcessBatchWriteFailure returns the database error and counts no
// logs.
func TestProcessBatchWriteFailure(t *testing.T) {
	DeployBlock = 1
	f, ch, _, _ := setup(t)
	errWrite := errors.New("disk full")
	s := newScanner(newScripted(f), ch, &failingBatchDB{Database: memorydb.New(), err: errWrite})
	if err := s.step(context.Background(), ch.Finalized()); !errors.Is(err, errWrite) {
		t.Fatalf("step err %v, want %v", err, errWrite)
	}
	wantStatus(t, s, 41, 40, false, 0)
}

// TestProcessKeepsOnlyDepositLogs stores only logs from the deposit contract
// with the deposit topic first, numbers them by their position among all
// block logs, and leaves the hash empty for a receipt without a transaction.
func TestProcessKeepsOnlyDepositLogs(t *testing.T) {
	DeployBlock = 1
	f, ch, blocks, expect := setup(t)
	b := blocks[0]
	if !expect[1] {
		t.Fatal("fixture has no deposit in block 1")
	}
	orig := f.receipts[b.Hash()]
	other := common.HexToAddress("0xbeef")
	rs := types.Receipts{
		{Logs: []*types.Log{
			{Address: other, Topics: []common.Hash{Topic}},
			{Address: Contract},
			{Address: Contract, Topics: []common.Hash{{0x01}}},
		}},
		orig[1],
		{Logs: []*types.Log{{Address: Contract, Topics: []common.Hash{Topic, {0x02}}, Data: []byte{7}}}},
	}
	f.receipts[b.Hash()] = rs
	s := newScanner(f, ch, memorydb.New())
	if err := s.step(context.Background(), ch.Finalized()); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, s, 1, 40, true, uint64(len(expect))+1)
	logs, err := s.Query(1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 2 {
		t.Fatalf("found %d deposit logs in block 1, want 2", len(logs))
	}
	if l := logs[0]; l.Index != 3 || l.TxIndex != 1 || l.TxHash != b.Transactions()[1].Hash() || l.BlockHash != b.Hash() || l.BlockNumber != 1 {
		t.Fatalf("first log metadata wrong: %+v", l)
	}
	if l := logs[1]; l.Index != 4 || l.TxIndex != 2 || l.TxHash != (common.Hash{}) || l.BlockHash != b.Hash() || l.Data[0] != 7 {
		t.Fatalf("second log metadata wrong: %+v", l)
	}
}

// TestQueryTopicFilters applies per-position alternatives; an empty
// position matches anything and extra positions never match.
func TestQueryTopicFilters(t *testing.T) {
	DeployBlock = 1
	f, ch, _, expect := setup(t)
	s := newScanner(f, ch, memorydb.New())
	if err := s.step(context.Background(), ch.Finalized()); err != nil {
		t.Fatal(err)
	}
	other := common.HexToHash("0x01")
	for _, tc := range []struct {
		name   string
		topics [][]common.Hash
		want   int
	}{
		{"none", nil, len(expect)},
		{"deposit topic", [][]common.Hash{{Topic}}, len(expect)},
		{"wildcard", [][]common.Hash{{}}, len(expect)},
		{"alternatives", [][]common.Hash{{other, Topic}}, len(expect)},
		{"other topic", [][]common.Hash{{other}}, 0},
		{"too many positions", [][]common.Hash{{Topic}, {}}, 0},
	} {
		logs, err := s.Query(1, 40, tc.topics)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(logs) != tc.want {
			t.Fatalf("%s: %d logs, want %d", tc.name, len(logs), tc.want)
		}
	}
}

// TestQuerySkipsUndecodableLogs ignores stored entries that do not decode
// and still returns the rest.
func TestQuerySkipsUndecodableLogs(t *testing.T) {
	DeployBlock = 1
	f, ch, _, expect := setup(t)
	db := memorydb.New()
	s := newScanner(f, ch, db)
	if err := s.step(context.Background(), ch.Finalized()); err != nil {
		t.Fatal(err)
	}
	db.Put(logKey(2, 0), []byte("{"))
	logs, err := s.Query(1, 40, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != len(expect) {
		t.Fatalf("found %d deposit logs, want %d", len(logs), len(expect))
	}
}

// TestCoversClampsToDeployBlock treats blocks below the deployment block as
// covered once the range above it is.
func TestCoversClampsToDeployBlock(t *testing.T) {
	DeployBlock = 1
	f, ch, blocks, _ := setup(t)
	s := newScanner(f, ch, memorydb.New())
	if s.Covers(0, 0) {
		t.Fatal("covers before scanning")
	}
	s.init(blocks[39].Header())
	if s.Covers(0, 40) {
		t.Fatal("covers before the historical scan")
	}
	if err := s.step(context.Background(), ch.Finalized()); err != nil {
		t.Fatal(err)
	}
	if !s.Covers(0, 40) {
		t.Fatal("range from block 0 not covered after a full scan")
	}
	if _, err := s.Query(0, 40, nil); err != nil {
		t.Fatal(err)
	}
}

// TestQueryIncompleteMessage names the scanned and requested ranges.
func TestQueryIncompleteMessage(t *testing.T) {
	DeployBlock = 1
	f, ch, blocks, _ := setup(t)
	s := newScanner(f, ch, memorydb.New())
	s.init(blocks[39].Header())
	_, err := s.Query(5, 10, nil)
	if !errors.Is(err, ErrIncomplete) {
		t.Fatalf("query err %v, want %v", err, ErrIncomplete)
	}
	if want := "deposit history scan in progress: have blocks 41..40 (done=false), requested 5..10"; err.Error() != want {
		t.Fatalf("query err %q, want %q", err, want)
	}
}

// TestLoopRunsOnceAndStopsOnCancel runs one step of each loop and returns
// when the context is done.
func TestLoopRunsOnceAndStopsOnCancel(t *testing.T) {
	DeployBlock = 1
	f, ch, blocks, expect := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	s := newScanner(f, ch, memorydb.New())
	s.loop(ctx, false)
	wantStatus(t, s, 1, 40, true, uint64(len(expect)))

	// The forward loop moves the top up to the finalized block.
	s = newScanner(f, ch, memorydb.New())
	s.init(blocks[29].Header())
	s.loop(ctx, true)
	wantStatus(t, s, 31, 40, false, uint64(len(expect))-6)
}

// TestLoopLogsAndRetries keeps going after a failed step until the context
// is done.
func TestLoopLogsAndRetries(t *testing.T) {
	DeployBlock = 1
	f, ch, _, _ := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := newScripted(f)
	var once sync.Once
	src.headers = func(from, count uint64, call int, hs []*types.Header) ([]*types.Header, error) {
		once.Do(func() { time.AfterFunc(50*time.Millisecond, cancel) })
		return nil, errors.New("peer gone")
	}
	s := newScanner(src, ch, memorydb.New())
	done := make(chan struct{})
	go func() {
		s.loop(ctx, false)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("loop did not stop after cancel")
	}
	wantStatus(t, s, 41, 40, false, 0)
}

// TestRunWithoutFinalized waits for a finalized block and stops on cancel.
func TestRunWithoutFinalized(t *testing.T) {
	DeployBlock = 1
	f, _, _, _ := setup(t)
	empty, err := chain.Open("", params.MergedTestChainConfig, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	src := newScripted(f)
	s := newScanner(src, empty, memorydb.New())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.Run(ctx)
	if got := src.totalHeaderCalls(); got != 0 {
		t.Fatalf("fetched %d header batches without a finalized block", got)
	}
	wantStatus(t, s, 0, 0, false, 0)
}
