package engineapi

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/beacon/engine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/pulsechainlite/pulselite/internal/chain"
	"github.com/pulsechainlite/pulselite/internal/config"
	"github.com/pulsechainlite/pulselite/internal/exec"
	"github.com/pulsechainlite/pulselite/internal/testutil"
	"github.com/pulsechainlite/pulselite/internal/verified"
)

// headerBackend is a testutil.Backend whose header answers can be broken.
type headerBackend struct {
	*testutil.Backend
	err   error
	forge bool
}

func (b *headerBackend) HeadersByHash(ctx context.Context, hashes []common.Hash) ([]*types.Header, error) {
	if b.err != nil {
		return nil, b.err
	}
	hs, err := b.Backend.HeadersByHash(ctx, hashes)
	if err == nil && b.forge {
		for i := range hs {
			h := types.CopyHeader(hs[i])
			h.Extra = []byte("forged")
			hs[i] = h
		}
	}
	return hs, err
}

// newAPIWith is newAPI with a chosen backend, hooks and chain config.
func newAPIWith(t *testing.T, tc *testutil.Chain, mode config.Mode, be verified.Backend, hooks Hooks) (*API, *chain.Chain) {
	t.Helper()
	ch, err := chain.Open("", tc.Config, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	src := verified.NewSource(memorydb.New(), be, ch)
	ex := exec.New(tc.Config, src, ch, 40)
	cfg := &config.Config{Mode: mode, ExecDeadline: 20 * time.Second, StateWindow: 120, MinerExtra: "pulselite"}
	return New(cfg, ex, ch, be, hooks), ch
}

func wantEngineErr(t *testing.T, err error, want *engine.EngineAPIError, data string) {
	t.Helper()
	var got *engine.EngineAPIError
	if !errors.As(err, &got) || got.ErrorCode() != want.ErrorCode() || got.Error() != want.Error() {
		t.Fatalf("err = %v, want %v", err, want)
	}
	var gotData string
	if d := got.ErrorData(); d != nil {
		gotData = d.(struct {
			Error string `json:"err"`
		}).Error
	}
	if gotData != data {
		t.Fatalf("error data = %q, want %q", gotData, data)
	}
}

func TestStaticMethods(t *testing.T) {
	tc := testutil.NewChain(1)
	api, _ := newAPI(t, tc, config.ModeFull)
	caps := api.ExchangeCapabilities([]string{"engine_newPayloadV3"})
	if len(caps) != len(capabilities) || caps[0] != "engine_exchangeCapabilities" {
		t.Fatalf("capabilities = %v", caps)
	}
	v := api.GetClientVersionV1(engine.ClientVersionV1{Code: "LH"})
	if len(v) != 1 || v[0] != (engine.ClientVersionV1{Code: "PL", Name: "pulselite", Version: "v" + Version, Commit: "0x00000000"}) {
		t.Fatalf("client version = %+v", v)
	}
	in := engine.TransitionConfigurationV1{TerminalBlockNumber: 7}
	if out, err := api.ExchangeTransitionConfigurationV1(in); err != nil || *out != in {
		t.Fatalf("transition config = %+v, %v", out, err)
	}
	st, err := api.NewPayloadV3(engine.ExecutableData{}, nil, nil)
	if st.Status != engine.INVALID || err != engine.UnsupportedFork {
		t.Fatalf("newPayloadV3 = %s, %v", st.Status, err)
	}
	resp, err := api.ForkchoiceUpdatedV3(engine.ForkchoiceStateV1{}, nil)
	if resp.PayloadStatus.Status != engine.INVALID || err != engine.UnsupportedFork {
		t.Fatalf("forkchoiceUpdatedV3 = %s, %v", resp.PayloadStatus.Status, err)
	}
}

func TestNetworkHead(t *testing.T) {
	tc := testutil.NewChain(1)
	api, _ := newAPI(t, tc, config.ModeFull)
	api.SetNetworkHead(10)
	api.SetNetworkHead(5)
	if api.NetworkHead() != 10 {
		t.Fatalf("network head = %d, want 10", api.NetworkHead())
	}
	api.SetNetworkHeadEstimate(7)
	if api.NetworkHead() != 7 || api.Busy() {
		t.Fatalf("network head = %d, busy %v", api.NetworkHead(), api.Busy())
	}
}

func TestNewPayloadParamChecks(t *testing.T) {
	tc := testutil.NewChain(1)
	api, _ := newAPI(t, tc, config.ModeFull)
	p := payload(tc.Blocks[0])
	p.Withdrawals = nil
	st, err := api.NewPayloadV2(p)
	if st.Status != engine.INVALID {
		t.Fatalf("status = %s", st.Status)
	}
	wantEngineErr(t, err, engine.InvalidParams, "nil withdrawals post-shanghai")

	p = payload(tc.Blocks[0])
	gas := uint64(0)
	p.BlobGasUsed = &gas
	_, err = api.NewPayloadV2(p)
	wantEngineErr(t, err, engine.InvalidParams, "blob fields not supported in V2")

	_, err = api.NewPayloadV1(payload(tc.Blocks[0]))
	wantEngineErr(t, err, engine.InvalidParams, "withdrawals not supported in V1")

	// Before Shanghai, withdrawals are refused.
	pre := *tc.Config
	pre.ShanghaiTime = nil
	ch, err := chain.Open("", &pre, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	be := &testutil.Backend{C: tc}
	preAPI := New(&config.Config{Mode: config.ModeFull, ExecDeadline: time.Second},
		exec.New(&pre, verified.NewSource(memorydb.New(), be, ch), ch, 40), ch, be, Hooks{})
	_, err = preAPI.NewPayloadV2(payload(tc.Blocks[0]))
	wantEngineErr(t, err, engine.InvalidParams, "non-nil withdrawals pre-shanghai")

	// A payload whose hash does not match carries the reason.
	p = payload(tc.Blocks[0])
	p.BlockHash = common.Hash{1}
	st, err = api.NewPayloadV2(p)
	if err != nil || st.Status != engine.INVALID || st.ValidationError == nil || *st.ValidationError == "" {
		t.Fatalf("bad hash: %+v, %v", st, err)
	}
}

func TestNewPayloadOutsideStateWindow(t *testing.T) {
	tc := testutil.NewChain(2)
	be := &testutil.Backend{C: tc}
	var seen atomic.Int32
	api, ch := newAPIWith(t, tc, config.ModeFull, be, Hooks{OnNewBlock: func(*types.Block) { seen.Add(1) }})
	api.SetNetworkHead(1 + 120 + 1)
	st, err := api.NewPayloadV2(payload(tc.Blocks[0]))
	if err != nil || st.Status != engine.SYNCING || be.Requests != 0 {
		t.Fatalf("status %s, err %v, %d proof requests", st.Status, err, be.Requests)
	}
	if ch.Block(tc.Blocks[0].Hash()) == nil || seen.Load() != 1 {
		t.Fatal("block not stored or hook not called")
	}
}

func TestNewPayloadWhileCatchingUp(t *testing.T) {
	tc := testutil.NewChain(2)
	api, ch := newAPI(t, tc, config.ModeFull)
	b := tc.Blocks[0]
	api.SetNetworkHead(1 + catchUpLag + 1)
	st, _ := api.NewPayloadV2(payload(b))
	if st.Status != engine.SYNCING {
		t.Fatalf("status = %s, want SYNCING", st.Status)
	}
	// The block is still validated in the background, and a forkchoice
	// update joins that validation.
	resp, _ := api.ForkchoiceUpdatedV2(fcu(b.Hash(), common.Hash{}, common.Hash{}), nil)
	deadline := time.Now().Add(20 * time.Second)
	for !ch.IsValid(b.Hash()) {
		if time.Now().After(deadline) {
			t.Fatal("block not validated in the background")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if resp.PayloadStatus.Status == engine.VALID && *resp.PayloadStatus.LatestValidHash != b.Hash() {
		t.Fatalf("latest valid hash = %x", *resp.PayloadStatus.LatestValidHash)
	}
	if resp, _ := api.ForkchoiceUpdatedV2(fcu(b.Hash(), common.Hash{}, common.Hash{}), nil); resp.PayloadStatus.Status != engine.VALID {
		t.Fatalf("fcu after validation = %s", resp.PayloadStatus.Status)
	}
}

func TestNewPayloadDeadline(t *testing.T) {
	tc := testutil.NewChain(1)
	api, ch := newAPI(t, tc, config.ModeFull)
	api.deadline = time.Nanosecond
	b := tc.Blocks[0]
	if st, _ := api.NewPayloadV2(payload(b)); st.Status != engine.SYNCING {
		t.Fatalf("status = %s, want SYNCING", st.Status)
	}
	deadline := time.Now().Add(20 * time.Second)
	for !ch.IsValid(b.Hash()) {
		if time.Now().After(deadline) {
			t.Fatal("validation did not finish after the deadline answer")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st, _ := api.NewPayloadV2(payload(b)); st.Status != engine.VALID {
		t.Fatalf("status after validation = %s", st.Status)
	}
}

func TestParentHeaderFetched(t *testing.T) {
	tc := testutil.NewChain(2)
	api, ch := newAPI(t, tc, config.ModeFull)
	// Block 2 arrives without block 1: its parent header comes from the backend.
	st, _ := api.NewPayloadV2(payload(tc.Blocks[1]))
	if st.Status != engine.VALID {
		t.Fatalf("status = %s", st.Status)
	}
	if ch.Header(tc.Blocks[0].Hash()) == nil {
		t.Fatal("parent header not stored")
	}

	for _, c := range []struct {
		name string
		be   *headerBackend
		want string
	}{
		{"backend fails", &headerBackend{Backend: &testutil.Backend{C: tc}, err: errors.New("upstream down")}, "upstream down"},
		{"forged parent", &headerBackend{Backend: &testutil.Backend{C: tc}, forge: true}, "upstream returned wrong parent header"},
	} {
		api, _ := newAPIWith(t, tc, config.ModeFull, c.be, Hooks{})
		err := api.validate(context.Background(), tc.Blocks[1])
		if err == nil || err.Error() != c.want {
			t.Errorf("%s: err = %v, want %s", c.name, err, c.want)
		}
		if st, _ := api.NewPayloadV2(payload(tc.Blocks[1])); st.Status != engine.SYNCING {
			t.Errorf("%s: status = %s, want SYNCING", c.name, st.Status)
		}
	}
}

func TestWorkerValidatesNewestFirst(t *testing.T) {
	tc := testutil.NewChain(3)
	ch, err := chain.Open("", tc.Config, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range append([]*types.Block{tc.Genesis}, tc.Blocks...) {
		ch.AddBlock(b)
	}
	be := &testutil.Backend{C: tc}
	src := verified.NewSource(memorydb.New(), be, ch)
	// No worker yet: queue three payloads, then start it.
	api := &API{mode: config.ModeFull, exec: exec.New(tc.Config, src, ch, 40), chain: ch, backend: be,
		jobs: map[common.Hash]*execJob{}, pending: map[common.Hash]*execJob{}, wake: make(chan struct{}, 1)}
	var jobs []*execJob
	for _, b := range tc.Blocks {
		jobs = append(jobs, api.startExec(b))
	}
	if again := api.startExec(tc.Blocks[0]); again != jobs[0] {
		t.Fatal("a queued payload was queued twice")
	}
	go api.worker()
	defer close(api.wake)
	for _, j := range jobs {
		select {
		case <-j.done:
		case <-time.After(30 * time.Second):
			t.Fatal("job did not finish")
		}
	}
	if jobs[0].err != errSkipped || jobs[1].err != errSkipped || jobs[0].valid || jobs[1].valid {
		t.Fatalf("older jobs: %v, %v; want skipped", jobs[0].err, jobs[1].err)
	}
	if jobs[2].err != nil || !jobs[2].valid || !ch.IsValid(tc.Blocks[2].Hash()) {
		t.Fatalf("newest job: %v", jobs[2].err)
	}
}

func TestForkchoiceChecks(t *testing.T) {
	tc := testutil.NewChain(3)
	be := &headerBackend{Backend: &testutil.Backend{C: tc}}
	var heads []uint64
	api, ch := newAPIWith(t, tc, config.ModeFull, be, Hooks{OnHead: func(h *types.Header) { heads = append(heads, h.Number.Uint64()) }})
	if resp, err := api.ForkchoiceUpdatedV2(fcu(common.Hash{}, common.Hash{}, common.Hash{}), nil); err != nil || resp.PayloadStatus.Status != engine.INVALID {
		t.Fatalf("zero head: %s, %v", resp.PayloadStatus.Status, err)
	}
	_, err := api.ForkchoiceUpdatedV1(fcu(tc.Blocks[0].Hash(), common.Hash{}, common.Hash{}), &engine.PayloadAttributes{Withdrawals: []*types.Withdrawal{}})
	wantEngineErr(t, err, engine.InvalidPayloadAttributes, "withdrawals not supported in V1")
	root := common.Hash{1}
	_, err = api.ForkchoiceUpdatedV2(fcu(tc.Blocks[0].Hash(), common.Hash{}, common.Hash{}), &engine.PayloadAttributes{BeaconRoot: &root})
	wantEngineErr(t, err, engine.InvalidPayloadAttributes, "parentBeaconBlockRoot not supported in V2")

	// An unknown head that the backend cannot supply leaves the node syncing.
	be.err = errors.New("upstream down")
	if resp, _ := api.ForkchoiceUpdatedV2(fcu(tc.Blocks[2].Hash(), common.Hash{}, common.Hash{}), nil); resp.PayloadStatus.Status != engine.SYNCING {
		t.Fatalf("unknown head: %s", resp.PayloadStatus.Status)
	}
	be.err, be.forge = nil, true
	if resp, _ := api.ForkchoiceUpdatedV2(fcu(tc.Blocks[2].Hash(), common.Hash{}, common.Hash{}), nil); resp.PayloadStatus.Status != engine.SYNCING || ch.Head() != nil {
		t.Fatalf("forged head: %s", resp.PayloadStatus.Status)
	}
	// A head known only to the backend is fetched by hash and followed.
	be.forge = false
	resp, _ := api.ForkchoiceUpdatedV2(fcu(tc.Blocks[2].Hash(), tc.Blocks[1].Hash(), tc.Blocks[0].Hash()), nil)
	if resp.PayloadStatus.Status != engine.SYNCING || ch.Head().Hash() != tc.Blocks[2].Hash() {
		t.Fatalf("fetched head: %s", resp.PayloadStatus.Status)
	}
	if len(heads) != 1 || heads[0] != 3 || api.NetworkHead() != 3 {
		t.Fatalf("OnHead calls %v, network head %d", heads, api.NetworkHead())
	}
	// Safe and finalized headers are fetched in the background.
	deadline := time.Now().Add(10 * time.Second)
	for ch.Safe() == nil || ch.Finalized() == nil {
		if time.Now().After(deadline) {
			t.Fatal("safe and finalized not set")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ch.Safe().Hash() != tc.Blocks[1].Hash() || ch.Finalized().Hash() != tc.Blocks[0].Hash() {
		t.Fatal("wrong safe or finalized block")
	}
	// Known safe and finalized headers are set at once.
	api.ForkchoiceUpdatedV2(fcu(tc.Blocks[2].Hash(), tc.Blocks[2].Hash(), tc.Blocks[1].Hash()), nil)
	if ch.Safe().Hash() != tc.Blocks[2].Hash() || ch.Finalized().Hash() != tc.Blocks[1].Hash() {
		t.Fatal("known safe or finalized not set")
	}
}

func TestBuildPayloadAttributeChecks(t *testing.T) {
	tc := testutil.NewChain(2)
	api, _ := newAPI(t, tc, config.ModeValidator)
	for _, b := range tc.Blocks {
		api.NewPayloadV2(payload(b))
	}
	head := tc.Blocks[1]
	state := fcu(head.Hash(), common.Hash{}, common.Hash{})
	_, err := api.ForkchoiceUpdatedV2(state, &engine.PayloadAttributes{Timestamp: head.Time(), Withdrawals: []*types.Withdrawal{}})
	wantEngineErr(t, err, engine.InvalidPayloadAttributes, "timestamp not after parent")
	_, err = api.ForkchoiceUpdatedV2(state, &engine.PayloadAttributes{Timestamp: head.Time() + 10})
	wantEngineErr(t, err, engine.InvalidPayloadAttributes, "missing withdrawals")

	// Payloads are never built on a head that is not validated.
	rpcAPI, _ := newAPI(t, tc, config.ModeRPC)
	rpcAPI.NewPayloadV2(payload(tc.Blocks[0]))
	if resp, _ := rpcAPI.ForkchoiceUpdatedV2(fcu(tc.Blocks[0].Hash(), common.Hash{}, common.Hash{}),
		&engine.PayloadAttributes{Timestamp: tc.Blocks[0].Time() + 10, Withdrawals: []*types.Withdrawal{}}); resp.PayloadID != nil {
		t.Fatal("payload built on an unvalidated head")
	}

	attrs := func(ts uint64) *engine.PayloadAttributes {
		return &engine.PayloadAttributes{Timestamp: ts, Withdrawals: []*types.Withdrawal{}}
	}
	first, err := api.ForkchoiceUpdatedV2(state, attrs(head.Time()+1))
	if err != nil || first.PayloadID == nil {
		t.Fatalf("first build: %v", err)
	}
	again, _ := api.ForkchoiceUpdatedV2(state, attrs(head.Time()+1))
	if *again.PayloadID != *first.PayloadID {
		t.Fatal("same attributes gave another payload id")
	}
	if _, err := api.GetPayloadV1(*first.PayloadID); err != engine.UnsupportedFork {
		t.Fatalf("V1 get of a V2 payload: %v", err)
	}
	// Only the 16 newest payloads are kept.
	for i := uint64(2); i <= 17; i++ {
		api.ForkchoiceUpdatedV2(state, attrs(head.Time()+i))
	}
	_, err = api.GetPayloadV2(*first.PayloadID)
	if err != engine.UnknownPayload {
		t.Fatalf("evicted payload: %v", err)
	}
	bad := *first.PayloadID
	bad[0] = byte(engine.PayloadV3)
	if _, err := api.GetPayloadV2(bad); err != engine.UnsupportedFork {
		t.Fatalf("V3 id: %v", err)
	}
}

func TestBuildPayloadV1(t *testing.T) {
	tc := testutil.NewChain(1)
	api, _ := newAPI(t, tc, config.ModeValidator)
	api.NewPayloadV2(payload(tc.Blocks[0]))
	head := tc.Blocks[0]
	resp, err := api.ForkchoiceUpdatedV1(fcu(head.Hash(), common.Hash{}, common.Hash{}), &engine.PayloadAttributes{Timestamp: head.Time() + 10})
	if err != nil || resp.PayloadID == nil || !resp.PayloadID.Is(engine.PayloadV1) {
		t.Fatalf("V1 build: %+v, %v", resp, err)
	}
	ep, err := api.GetPayloadV1(*resp.PayloadID)
	if err != nil || ep.ParentHash != head.Hash() || ep.Number != 2 {
		t.Fatalf("V1 payload = %+v, %v", ep, err)
	}
	if st, _ := api.NewPayloadV2(*ep); st.Status != engine.VALID {
		t.Fatalf("V1 payload re-import: %s", st.Status)
	}
}

func TestBuildFailsWithoutState(t *testing.T) {
	tc := testutil.NewChain(1)
	api, ch := newAPIWith(t, tc, config.ModeValidator, &testutil.Backend{C: tc, Corrupt: true}, Hooks{})
	head := tc.Blocks[0]
	ch.AddBlock(head)
	ch.MarkValid(head.Hash())
	resp, err := api.ForkchoiceUpdatedV2(fcu(head.Hash(), common.Hash{}, common.Hash{}),
		&engine.PayloadAttributes{Timestamp: head.Time() + 10, Withdrawals: []*types.Withdrawal{}})
	if err != nil || resp.PayloadID == nil {
		t.Fatalf("build on a valid head: %+v, %v", resp, err)
	}
	_, err = api.GetPayloadV2(*resp.PayloadID)
	var e *engine.EngineAPIError
	if !errors.As(err, &e) || e.ErrorCode() != engine.GenericServerError.ErrorCode() || e.ErrorData() == nil {
		t.Fatalf("err = %v, want a server error with the cause", err)
	}
}

func TestPayloadBodies(t *testing.T) {
	tc := testutil.NewChain(4)
	var fetched []common.Hash
	var hooks Hooks
	api, ch := newAPIWith(t, tc, config.ModeRPC, &testutil.Backend{C: tc}, hooks)
	api.hooks.FetchBody = func(_ context.Context, h common.Hash) error {
		fetched = append(fetched, h)
		if h == tc.Blocks[3].Hash() {
			return errors.New("no peers")
		}
		ch.AddBlock(tc.Blocks[1])
		return nil
	}
	ch.AddBlock(tc.Genesis)
	ch.AddBlock(tc.Blocks[0])
	ch.AddHeader(tc.Blocks[1].Header())
	ch.AddHeader(tc.Blocks[2].Header())
	ch.AddHeader(tc.Blocks[3].Header())
	if _, err := ch.SetHead(tc.Blocks[2].Hash()); err != nil {
		t.Fatal(err)
	}

	bodies := api.GetPayloadBodiesByHashV1([]common.Hash{tc.Blocks[0].Hash(), tc.Blocks[1].Hash(), {0xaa}, tc.Blocks[3].Hash()})
	if len(bodies) != 4 || bodies[0] == nil || len(bodies[0].TransactionData) != len(tc.Blocks[0].Transactions()) ||
		len(bodies[0].Withdrawals) != len(tc.Blocks[0].Withdrawals()) {
		t.Fatalf("bodies = %+v", bodies)
	}
	if bodies[1] == nil || len(bodies[1].TransactionData) != len(tc.Blocks[1].Transactions()) || bodies[2] != nil || bodies[3] != nil {
		t.Fatalf("fetched %v, unknown %v, failed %v", bodies[1], bodies[2], bodies[3])
	}
	if len(fetched) != 2 || fetched[0] != tc.Blocks[1].Hash() || fetched[1] != tc.Blocks[3].Hash() {
		t.Fatalf("fetched %v", fetched)
	}
	want, _ := tc.Blocks[0].Transactions()[0].MarshalBinary()
	if string(bodies[0].TransactionData[0]) != string(want) {
		t.Fatal("transaction not in its binary encoding")
	}

	byRange, err := api.GetPayloadBodiesByRangeV1(1, 2)
	if err != nil || len(byRange) != 2 || byRange[0] == nil || byRange[1] == nil {
		t.Fatalf("range = %v, %v", byRange, err)
	}
	_, err = api.GetPayloadBodiesByRangeV1(0, 1)
	wantEngineErr(t, err, engine.InvalidParams, "invalid start or count: 0 1")
	_, err = api.GetPayloadBodiesByRangeV1(1, 0)
	wantEngineErr(t, err, engine.InvalidParams, "invalid start or count: 1 0")
	_, err = api.GetPayloadBodiesByRangeV1(1, 1025)
	wantEngineErr(t, err, engine.TooLargeRequest, "requested count too large: 1025")
	// Block 3 has no body and no fetch hook result; it is null.
	api.hooks.FetchBody = nil
	byRange, err = api.GetPayloadBodiesByRangeV1(3, 1)
	if err != nil || len(byRange) != 1 || byRange[0] != nil {
		t.Fatalf("range without body = %v, %v", byRange, err)
	}
	if got := toBody(nil); got != nil {
		t.Fatal("body for nil")
	}
}
