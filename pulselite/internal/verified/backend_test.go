package verified_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/pulsechainlite/pulselite/internal/proof"
	"github.com/pulsechainlite/pulselite/internal/testutil"
	"github.com/pulsechainlite/pulselite/internal/upstream"
	"github.com/pulsechainlite/pulselite/internal/verified"
)

// fakeUpstream answers eth_getProof, eth_getCode, eth_getBlockByHash and
// eth_createAccessList from a testutil chain, recording the arguments.
type fakeUpstream struct {
	tc *testutil.Chain
	be *testutil.Backend

	mu          sync.Mutex
	proofArgs   [][]string // slots, then the block argument
	codeArgs    []string
	blockByHash map[common.Hash]json.RawMessage
}

func (f *fakeUpstream) GetProof(ctx context.Context, addr common.Address, slots []string, block rpc.BlockNumberOrHash) (*proof.AccountResult, error) {
	f.mu.Lock()
	f.proofArgs = append(f.proofArgs, append(append([]string{}, slots...), block.String()))
	f.mu.Unlock()
	if block.String() != f.tc.Genesis.Hash().Hex() {
		return nil, fmt.Errorf("unknown block %s", block.String())
	}
	var hs []common.Hash
	for _, s := range slots {
		hs = append(hs, common.HexToHash(s))
	}
	res, err := f.be.Proofs(ctx, verified.BlockRef{Hash: f.tc.Genesis.Hash()}, []verified.ProofRequest{{Address: addr, Slots: hs}})
	if err != nil {
		return nil, err
	}
	return res[0], nil
}

func (f *fakeUpstream) GetCode(addr common.Address, block rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	f.mu.Lock()
	f.codeArgs = append(f.codeArgs, block.String())
	f.mu.Unlock()
	if addr == (common.Address{}) {
		return nil, errors.New("no code for the zero address")
	}
	return f.tc.State(f.tc.Genesis.Root()).GetCode(addr), nil
}

func (f *fakeUpstream) GetBlockByHash(h common.Hash, _ bool) (json.RawMessage, error) {
	if raw, ok := f.blockByHash[h]; ok {
		return raw, nil
	}
	if hdr := f.tc.Header(h); hdr != nil {
		return json.Marshal(hdr)
	}
	return json.RawMessage("null"), nil
}

func (f *fakeUpstream) CreateAccessList(call verified.CallHint, block string) (map[string]any, error) {
	if call.To == nil {
		return nil, errors.New("contract creation not supported")
	}
	return map[string]any{"accessList": types.AccessList{{Address: *call.To, StorageKeys: []common.Hash{{1}}}}, "gasUsed": "0x5208"}, nil
}

func upstreamBackend(t *testing.T, tc *testutil.Chain) (*verified.RPCBackend, *fakeUpstream) {
	t.Helper()
	fake := &fakeUpstream{tc: tc, be: &testutil.Backend{C: tc}, blockByHash: map[common.Hash]json.RawMessage{}}
	srv := rpc.NewServer()
	if err := srv.RegisterName("eth", fake); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Stop)
	return &verified.RPCBackend{Pool: upstream.NewPoolFromClients(map[string]*rpc.Client{"fake": rpc.DialInProc(srv)})}, fake
}

func TestRPCBackendServesVerifiedState(t *testing.T) {
	tc := testutil.NewChain(1)
	be, fake := upstreamBackend(t, tc)
	src := verified.NewSource(memorydb.New(), be, openChain(t, tc))
	root := tc.Genesis.Root()
	ref := verified.BlockRef{Hash: tc.Genesis.Hash(), Number: 0}
	var got read
	if _, err := src.Run(context.Background(), root, ref, 10, readAll(tc.Store, root, src, &got)); err != nil {
		t.Fatal(err)
	}
	full := tc.State(root)
	if !got.balance.Eq(full.GetBalance(tc.Store)) || string(got.code) != string(full.GetCode(tc.Store)) ||
		got.slot != full.GetState(tc.Store, common.BigToHash(big.NewInt(1))) {
		t.Fatalf("read %+v does not match the full state", got)
	}
	// Slots go out 32-byte padded and the block by hash.
	sawSlot := false
	for _, args := range fake.proofArgs {
		if args[len(args)-1] != ref.Hash.Hex() {
			t.Fatalf("block argument %q, want %s", args[len(args)-1], ref.Hash.Hex())
		}
		for _, s := range args[:len(args)-1] {
			if len(s) != 66 {
				t.Fatalf("slot %q is not 32-byte padded", s)
			}
			sawSlot = true
		}
	}
	if !sawSlot || len(fake.codeArgs) == 0 || fake.codeArgs[0] != ref.Hash.Hex() {
		t.Fatalf("proof args %v, code args %v", fake.proofArgs, fake.codeArgs)
	}
}

func TestRPCBackendErrors(t *testing.T) {
	tc := testutil.NewChain(1)
	be, fake := upstreamBackend(t, tc)
	ctx := context.Background()
	ref := verified.BlockRef{Number: 5}

	_, err := be.Codes(ctx, ref, []verified.CodeRequest{{Address: common.Address{}}})
	wantErr(t, err, "1/1 upstream requests failed, first: upstream fake: no code for the zero address")
	codes, err := be.Codes(ctx, ref, []verified.CodeRequest{
		{Address: tc.Store, Hash: crypto.Keccak256Hash(testutil.StoreCode)},
		{Address: tc.Sender, Hash: types.EmptyCodeHash},
	})
	if err != nil || string(codes[0]) != string(testutil.StoreCode) || len(codes[1]) != 0 {
		t.Fatalf("codes = %x, %v", codes, err)
	}

	hs, err := be.HeadersByHash(ctx, []common.Hash{tc.Blocks[0].Hash(), tc.Genesis.Hash()})
	if err != nil || len(hs) != 2 || hs[0].Hash() != tc.Blocks[0].Hash() || hs[1].Hash() != tc.Genesis.Hash() {
		t.Fatalf("headers = %v, %v", hs, err)
	}
	unknown := common.Hash{0xaa}
	_, err = be.HeadersByHash(ctx, []common.Hash{unknown})
	wantErr(t, err, fmt.Sprintf("header %x not found upstream", unknown))
	garbled := common.Hash{0xbb}
	fake.blockByHash[garbled] = json.RawMessage(`{"number":"zz"}`)
	_, err = be.HeadersByHash(ctx, []common.Hash{garbled})
	wantErr(t, err, fmt.Sprintf(`decode header %x: json: cannot unmarshal hex string without 0x prefix into Go struct field Header.number of type *hexutil.Big`, garbled))

	_, err = be.Proofs(ctx, ref, []verified.ProofRequest{{Address: tc.Sender}})
	wantErr(t, err, "1/1 upstream requests failed, first: upstream fake: unknown block 0x5")
}

func TestRPCBackendAccessLists(t *testing.T) {
	tc := testutil.NewChain(1)
	be, _ := upstreamBackend(t, tc)
	calls := []verified.CallHint{{From: tc.Sender, To: &tc.Store}, {From: tc.Sender}}
	lists, err := be.AccessLists(context.Background(), verified.BlockRef{Number: 1}, calls)
	if err != nil {
		t.Fatal(err)
	}
	// A failed hint is nil; it never fails the batch.
	if len(lists) != 2 || len(lists[0]) != 1 || lists[0][0].Address != tc.Store || lists[1] != nil {
		t.Fatalf("lists = %v", lists)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := be.AccessLists(ctx, verified.BlockRef{Number: 1}, calls); err != context.Canceled {
		t.Fatalf("cancelled: err = %v, want %v", err, context.Canceled)
	}
}

func wantErr(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %s", err, want)
	}
}

func TestFixtureRecordAndReplay(t *testing.T) {
	tc := testutil.NewChain(2)
	root := tc.Genesis.Root()
	ref := genesisRef(tc)
	hintCalls := []verified.CallHint{{From: tc.Sender, To: &tc.Store}}
	inner := hinting{&faultyBackend{Backend: &testutil.Backend{C: tc}, hints: func(c []verified.CallHint) ([]types.AccessList, error) {
		return []types.AccessList{{{Address: tc.Store, StorageKeys: []common.Hash{}}}}, nil
	}}}
	rec := verified.NewRecorder(inner)
	src := verified.NewSource(memorydb.New(), rec, openChain(t, tc))
	var got read
	if _, err := src.Run(context.Background(), root, ref, 10, func(r *verified.Reader) error {
		r.ResolveHeader(tc.Blocks[1].Hash(), 2)
		return readAll(tc.Store, root, src, &got)(r)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rec.AccessLists(context.Background(), ref, hintCalls); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "fixture.json")
	if err := rec.F.Save(path); err != nil {
		t.Fatal(err)
	}
	f, err := verified.LoadFixture(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Accounts) == 0 || len(f.Slots) == 0 || len(f.Codes) == 0 || len(f.Headers) != 1 || len(f.Hints) != 1 {
		t.Fatalf("fixture has %d accounts, %d slots, %d codes, %d headers, %d hints",
			len(f.Accounts), len(f.Slots), len(f.Codes), len(f.Headers), len(f.Hints))
	}

	replay := &verified.Replay{F: f}
	ch := openChain(t, tc)
	again := verified.NewSource(memorydb.New(), replay, ch)
	var replayed read
	if _, err := again.Run(context.Background(), root, ref, 10, func(r *verified.Reader) error {
		r.ResolveHeader(tc.Blocks[1].Hash(), 2)
		return readAll(tc.Store, root, again, &replayed)(r)
	}); err != nil {
		t.Fatal(err)
	}
	if !replayed.balance.Eq(got.balance) || replayed.slot != got.slot || string(replayed.code) != string(got.code) || replay.Requests == 0 {
		t.Fatalf("replayed %+v, recorded %+v, %d requests", replayed, got, replay.Requests)
	}
	if ch.Header(tc.Blocks[1].Hash()) == nil {
		t.Fatal("replayed header not added")
	}
	lists, err := replay.AccessLists(context.Background(), ref, append(hintCalls, verified.CallHint{From: tc.Store}))
	if err != nil || len(lists) != 2 || lists[0][0].Address != tc.Store || lists[1] != nil {
		t.Fatalf("replayed hints = %v, %v", lists, err)
	}
}

func TestReplayMissingEntries(t *testing.T) {
	r := &verified.Replay{F: verified.NewFixture()}
	ctx := context.Background()
	ref := verified.BlockRef{Number: 3}
	addr := common.HexToAddress("0x1")
	_, err := r.Proofs(ctx, ref, []verified.ProofRequest{{Address: addr}})
	wantErr(t, err, fmt.Sprintf("fixture: no account proof for %s at #3", addr))
	r.F.Accounts[fmt.Sprintf("3:%s", addr.Hex())] = &proof.AccountResult{Address: addr}
	slot := common.Hash{1}
	_, err = r.Proofs(ctx, ref, []verified.ProofRequest{{Address: addr, Slots: []common.Hash{slot}}})
	wantErr(t, err, fmt.Sprintf("fixture: no storage proof for %s slot %s at #3", addr, slot))
	_, err = r.Codes(ctx, ref, []verified.CodeRequest{{Address: addr}})
	wantErr(t, err, fmt.Sprintf("fixture: no code for %s at #3", addr))
	_, err = r.HeadersByHash(ctx, []common.Hash{{2}})
	wantErr(t, err, fmt.Sprintf("fixture: no header %x", common.Hash{2}))
	_, err = r.AccessLists(ctx, ref, nil)
	wantErr(t, err, "fixture has no hints")
	if r.Requests != 2 {
		t.Fatalf("requests = %d, want 2", r.Requests)
	}
}

func TestRecorderPassesErrors(t *testing.T) {
	tc := testutil.NewChain(1)
	boom := errors.New("upstream down")
	rec := verified.NewRecorder(&faultyBackend{Backend: &testutil.Backend{C: tc}, proofsErr: boom, codesErr: boom, headersErr: boom})
	ctx := context.Background()
	if _, err := rec.Proofs(ctx, genesisRef(tc), []verified.ProofRequest{{Address: tc.Sender}}); err != boom {
		t.Fatalf("proofs err = %v", err)
	}
	if _, err := rec.Codes(ctx, genesisRef(tc), []verified.CodeRequest{{Address: tc.Store}}); err != boom {
		t.Fatalf("codes err = %v", err)
	}
	if _, err := rec.HeadersByHash(ctx, []common.Hash{tc.Genesis.Hash()}); err != boom {
		t.Fatalf("headers err = %v", err)
	}
	_, err := rec.AccessLists(ctx, genesisRef(tc), nil)
	wantErr(t, err, "inner backend has no hints")
	failing := verified.NewRecorder(hinting{&faultyBackend{Backend: &testutil.Backend{C: tc},
		hints: func([]verified.CallHint) ([]types.AccessList, error) { return nil, boom }}})
	if _, err := failing.AccessLists(ctx, genesisRef(tc), nil); err != boom {
		t.Fatalf("hints err = %v", err)
	}
	if len(rec.F.Accounts)+len(rec.F.Codes)+len(rec.F.Headers)+len(failing.F.Hints) != 0 {
		t.Fatal("failed requests were recorded")
	}
}

func TestLoadFixtureErrors(t *testing.T) {
	dir := t.TempDir()
	if _, err := verified.LoadFixture(filepath.Join(dir, "missing.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("err = %v, want not exist", err)
	}
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := verified.LoadFixture(bad)
	wantErr(t, err, "unexpected end of JSON input")
	if err := verified.NewFixture().Save(filepath.Join(dir, "no", "such", "dir.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("save err = %v, want not exist", err)
	}
}
