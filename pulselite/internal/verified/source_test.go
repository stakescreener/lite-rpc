package verified_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/holiman/uint256"
	"github.com/pulsechainlite/pulselite/internal/chain"
	"github.com/pulsechainlite/pulselite/internal/proof"
	"github.com/pulsechainlite/pulselite/internal/testutil"
	"github.com/pulsechainlite/pulselite/internal/verified"
)

// faultyBackend is a testutil.Backend whose answers can be broken per kind.
type faultyBackend struct {
	*testutil.Backend
	proofsErr, codesErr, headersErr error
	wrongCode, wrongHeader          bool
	hints                           func(calls []verified.CallHint) ([]types.AccessList, error)
	codeRequests                    atomic.Int32
}

func (f *faultyBackend) Proofs(ctx context.Context, at verified.BlockRef, reqs []verified.ProofRequest) ([]*proof.AccountResult, error) {
	if f.proofsErr != nil {
		return nil, f.proofsErr
	}
	return f.Backend.Proofs(ctx, at, reqs)
}

func (f *faultyBackend) Codes(ctx context.Context, at verified.BlockRef, reqs []verified.CodeRequest) ([][]byte, error) {
	f.codeRequests.Add(1)
	if f.codesErr != nil {
		return nil, f.codesErr
	}
	out, err := f.Backend.Codes(ctx, at, reqs)
	if f.wrongCode {
		for i := range out {
			out[i] = append(out[i], 0x00)
		}
	}
	return out, err
}

func (f *faultyBackend) HeadersByHash(ctx context.Context, hashes []common.Hash) ([]*types.Header, error) {
	if f.headersErr != nil {
		return nil, f.headersErr
	}
	out, err := f.Backend.HeadersByHash(ctx, hashes)
	if f.wrongHeader {
		for i := range out {
			h := types.CopyHeader(out[i])
			h.Extra = []byte("forged")
			out[i] = h
		}
	}
	return out, err
}

// hinting adds access-list hints to a faultyBackend.
type hinting struct{ *faultyBackend }

func (h hinting) AccessLists(_ context.Context, _ verified.BlockRef, calls []verified.CallHint) ([]types.AccessList, error) {
	return h.hints(calls)
}

func genesisRef(tc *testutil.Chain) verified.BlockRef {
	return verified.BlockRef{Hash: tc.Genesis.Hash(), Number: 0}
}

func openChain(t *testing.T, tc *testutil.Chain) *chain.Chain {
	t.Helper()
	ch, err := chain.Open("", tc.Config, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	ch.AddHeader(tc.Genesis.Header())
	return ch
}

type read struct {
	balance *uint256.Int
	nonce   uint64
	code    []byte
	slot    common.Hash
}

// readAll reads balance, nonce, code and slot 1 of addr.
func readAll(addr common.Address, root common.Hash, s *verified.Source, out *read) verified.RunFunc {
	return func(r *verified.Reader) error {
		sdb, err := state.NewWithReader(root, s.StateDatabase(), r)
		if err != nil {
			return err
		}
		out.balance = sdb.GetBalance(addr)
		out.nonce = sdb.GetNonce(addr)
		out.code = sdb.GetCode(addr)
		out.slot = sdb.GetState(addr, common.BigToHash(big.NewInt(1)))
		return nil
	}
}

func TestRunResolvesAndCachesState(t *testing.T) {
	tc := testutil.NewChain(1)
	be := &testutil.Backend{C: tc}
	src := verified.NewSource(memorydb.New(), be, openChain(t, tc))
	if src.Chain() == nil {
		t.Fatal("source has no chain")
	}
	root := tc.Genesis.Root()
	full := tc.State(root)
	var got read
	stats, err := src.Run(context.Background(), root, genesisRef(tc), 10, readAll(tc.Store, root, src, &got))
	if err != nil {
		t.Fatal(err)
	}
	if !got.balance.Eq(full.GetBalance(tc.Store)) || got.nonce != full.GetNonce(tc.Store) ||
		string(got.code) != string(full.GetCode(tc.Store)) || got.slot != full.GetState(tc.Store, common.BigToHash(big.NewInt(1))) {
		t.Fatalf("read %+v does not match the full state", got)
	}
	if stats.Rounds < 2 || stats.Fetched == 0 {
		t.Fatalf("stats = %+v, want a fetch round", stats)
	}
	if !src.HasNode(root) {
		t.Fatal("state root not cached")
	}
	// The second run resolves everything from the cache.
	before := be.Requests
	stats, err = src.Run(context.Background(), root, genesisRef(tc), 10, readAll(tc.Store, root, src, &got))
	if err != nil || stats.Rounds != 1 || stats.Fetched != 0 || be.Requests != before {
		t.Fatalf("cached run: stats %+v, err %v, %d new requests", stats, err, be.Requests-before)
	}
}

func TestRunReturnsFunctionError(t *testing.T) {
	tc := testutil.NewChain(1)
	src := verified.NewSource(memorydb.New(), &testutil.Backend{C: tc}, openChain(t, tc))
	want := errors.New("caller failed")
	_, err := src.Run(context.Background(), tc.Genesis.Root(), genesisRef(tc), 10, func(*verified.Reader) error { return want })
	if err != want {
		t.Fatalf("err = %v, want %v", err, want)
	}
}

func TestRunRoundLimit(t *testing.T) {
	tc := testutil.NewChain(1)
	src := verified.NewSource(memorydb.New(), &testutil.Backend{C: tc}, openChain(t, tc))
	root := tc.Genesis.Root()
	stats, err := src.Run(context.Background(), root, genesisRef(tc), 1, func(r *verified.Reader) error {
		_, err := r.Account(tc.Sender)
		return err
	})
	want := fmt.Sprintf("%v after 1 rounds (1 items still missing: account %s)", verified.ErrTooManyRounds, tc.Sender.Hex())
	if !errors.Is(err, verified.ErrTooManyRounds) || err.Error() != want {
		t.Fatalf("err = %v, want %s", err, want)
	}
	if stats.Rounds != 1 {
		t.Fatalf("rounds = %d, want 1", stats.Rounds)
	}
}

func TestRunStopsWhenCancelled(t *testing.T) {
	tc := testutil.NewChain(1)
	src := verified.NewSource(memorydb.New(), &testutil.Backend{C: tc}, openChain(t, tc))
	root := tc.Genesis.Root()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var got read
	if _, err := src.Run(ctx, root, genesisRef(tc), 10, readAll(tc.Sender, root, src, &got)); err != context.Canceled {
		t.Fatalf("err = %v, want %v", err, context.Canceled)
	}
}

func TestRunRejectsBadWitness(t *testing.T) {
	tc := testutil.NewChain(1)
	root := tc.Genesis.Root()
	ref := genesisRef(tc)
	run := func(be verified.Backend, addr common.Address) error {
		src := verified.NewSource(memorydb.New(), be, openChain(t, tc))
		var got read
		_, err := src.Run(context.Background(), root, ref, 10, readAll(addr, root, src, &got))
		return err
	}
	boom := errors.New("upstream down")
	cases := []struct {
		name string
		be   verified.Backend
		addr common.Address
		want string
	}{
		{"proofs fail", &faultyBackend{Backend: &testutil.Backend{C: tc}, proofsErr: boom}, tc.Sender,
			"fetch proofs at #0: upstream down"},
		{"codes fail", &faultyBackend{Backend: &testutil.Backend{C: tc}, codesErr: boom}, tc.Store,
			"fetch code: upstream down"},
		{"wrong code", &faultyBackend{Backend: &testutil.Backend{C: tc}, wrongCode: true}, tc.Store,
			fmt.Sprintf("code for %x rejected: code hash mismatch: have %x want %x", tc.Store,
				crypto.Keccak256Hash(append(common.CopyBytes(testutil.StoreCode), 0x00)), crypto.Keccak256Hash(testutil.StoreCode))},
	}
	for _, c := range cases {
		if err := run(c.be, c.addr); err == nil || err.Error() != c.want {
			t.Errorf("%s: err = %v, want %s", c.name, err, c.want)
		}
	}
	err := run(&testutil.Backend{C: tc, Corrupt: true}, tc.Sender)
	if err == nil || !strings.HasPrefix(err.Error(), fmt.Sprintf("proof for %x rejected: ", tc.Sender)) {
		t.Fatalf("corrupt proof: err = %v", err)
	}
}

func TestResolveHeader(t *testing.T) {
	tc := testutil.NewChain(3)
	ch := openChain(t, tc)
	ch.AddHeader(tc.Blocks[0].Header())
	known, missing := tc.Blocks[0].Header(), tc.Blocks[1].Header()
	root := tc.Genesis.Root()

	src := verified.NewSource(memorydb.New(), &testutil.Backend{C: tc}, ch)
	var gotKnown, gotMissing *types.Header
	stats, err := src.Run(context.Background(), root, genesisRef(tc), 10, func(r *verified.Reader) error {
		gotKnown = r.ResolveHeader(known.Hash(), 1)
		gotMissing = r.ResolveHeader(missing.Hash(), 2)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotKnown.Hash() != known.Hash() || gotMissing == nil || gotMissing.Hash() != missing.Hash() || stats.Rounds != 2 {
		t.Fatalf("known %v, missing %v, rounds %d", gotKnown, gotMissing, stats.Rounds)
	}
	if ch.Header(missing.Hash()) == nil {
		t.Fatal("fetched header not added to the chain")
	}

	other := tc.Blocks[2].Header()
	for _, c := range []struct {
		name string
		be   *faultyBackend
		want string
	}{
		{"headers fail", &faultyBackend{Backend: &testutil.Backend{C: tc}, headersErr: errors.New("upstream down")}, "fetch headers: upstream down"},
		{"forged header", &faultyBackend{Backend: &testutil.Backend{C: tc}, wrongHeader: true}, fmt.Sprintf("header %x rejected: hash mismatch", other.Hash())},
	} {
		src := verified.NewSource(memorydb.New(), c.be, openChain(t, tc))
		_, err := src.Run(context.Background(), root, genesisRef(tc), 10, func(r *verified.Reader) error {
			r.ResolveHeader(other.Hash(), 3)
			return nil
		})
		if err == nil || err.Error() != c.want {
			t.Errorf("%s: err = %v, want %s", c.name, err, c.want)
		}
	}

	// Without a chain no header resolves.
	src = verified.NewSource(memorydb.New(), &testutil.Backend{C: tc}, nil)
	src.Run(context.Background(), root, genesisRef(tc), 10, func(r *verified.Reader) error {
		if h := r.ResolveHeader(known.Hash(), 1); h != nil {
			t.Fatal("header resolved without a chain")
		}
		return nil
	})
}

func TestPrefetchWarmsCache(t *testing.T) {
	tc := testutil.NewChain(1)
	be := &testutil.Backend{C: tc}
	src := verified.NewSource(memorydb.New(), be, openChain(t, tc))
	root := tc.Genesis.Root()
	ref := genesisRef(tc)
	var got read
	n := src.Prefetch(context.Background(), root, ref, func(r *verified.Reader) {
		readAll(tc.Store, root, src, &got)(r)
	})
	if n == 0 {
		t.Fatal("prefetch fetched nothing")
	}
	full := tc.State(root)
	if !got.balance.Eq(full.GetBalance(tc.Store)) || got.slot != full.GetState(tc.Store, common.BigToHash(big.NewInt(1))) {
		t.Fatalf("inline reads %+v do not match the full state", got)
	}
	before := be.Requests
	stats, err := src.Run(context.Background(), root, ref, 10, readAll(tc.Store, root, src, &got))
	if err != nil || stats.Rounds != 1 || be.Requests != before {
		t.Fatalf("after prefetch: stats %+v, err %v, %d requests", stats, err, be.Requests-before)
	}
}

func TestPrefetchAccounts(t *testing.T) {
	tc := testutil.NewChain(1)
	be := &testutil.Backend{C: tc}
	src := verified.NewSource(memorydb.New(), be, openChain(t, tc))
	root := tc.Genesis.Root()
	addrs := []common.Address{tc.Sender, tc.Store}
	if err := src.PrefetchAccounts(context.Background(), root, genesisRef(tc), addrs); err != nil {
		t.Fatal(err)
	}
	if be.Requests != 2 {
		t.Fatalf("%d proof requests, want 2", be.Requests)
	}
	// Accounts already cached are not fetched again.
	if err := src.PrefetchAccounts(context.Background(), root, genesisRef(tc), addrs); err != nil || be.Requests != 2 {
		t.Fatalf("second prefetch: err %v, %d requests", err, be.Requests)
	}
	bad := verified.NewSource(memorydb.New(), &faultyBackend{Backend: be, proofsErr: errors.New("upstream down")}, openChain(t, tc))
	err := bad.PrefetchAccounts(context.Background(), root, genesisRef(tc), addrs)
	if err == nil || err.Error() != "fetch proofs at #0: upstream down" {
		t.Fatalf("err = %v", err)
	}
}

func TestPrefetchHinted(t *testing.T) {
	tc := testutil.NewChain(1)
	be := &faultyBackend{Backend: &testutil.Backend{C: tc}}
	src := verified.NewSource(memorydb.New(), be, openChain(t, tc))
	root := tc.Genesis.Root()
	slots := []common.Hash{common.BigToHash(big.NewInt(1)), common.BigToHash(big.NewInt(2))}
	lists := []types.AccessList{{{Address: tc.Store, StorageKeys: slots}}}
	n, err := src.PrefetchHinted(context.Background(), root, genesisRef(tc), []common.Address{tc.Sender}, lists)
	if err != nil {
		t.Fatal(err)
	}
	// Sender, the store account, and in the second pass its two slots.
	if n != 5 {
		t.Fatalf("fetched %d items, want 5", n)
	}
	before := be.Requests
	stats, err := src.Run(context.Background(), root, genesisRef(tc), 10, func(r *verified.Reader) error {
		for _, s := range slots {
			if _, err := r.Storage(tc.Store, s); err != nil {
				return err
			}
		}
		_, err := r.Account(tc.Sender)
		return err
	})
	if err != nil || stats.Rounds != 1 || be.Requests != before {
		t.Fatalf("hinted state not cached: stats %+v, err %v", stats, err)
	}
	if n, err := src.PrefetchHinted(context.Background(), root, genesisRef(tc), []common.Address{tc.Sender}, lists); n != 0 || err != nil {
		t.Fatalf("second prefetch fetched %d, err %v", n, err)
	}

	be.proofsErr = errors.New("upstream down")
	cold := verified.NewSource(memorydb.New(), be, openChain(t, tc))
	if _, err := cold.PrefetchHinted(context.Background(), root, genesisRef(tc), nil, lists); err == nil || err.Error() != "fetch proofs at #0: upstream down" {
		t.Fatalf("err = %v", err)
	}
}

func TestHints(t *testing.T) {
	tc := testutil.NewChain(1)
	be := &faultyBackend{Backend: &testutil.Backend{C: tc}}
	src := verified.NewSource(memorydb.New(), be, nil)
	calls := []verified.CallHint{{From: tc.Sender, To: &tc.Store}}
	if lists, ok := src.Hints(context.Background(), genesisRef(tc), calls); ok || lists != nil {
		t.Fatalf("hints from a backend without them: %v, %v", lists, ok)
	}
	want := types.AccessList{{Address: tc.Store}}
	be.hints = func(c []verified.CallHint) ([]types.AccessList, error) {
		if len(c) != 1 || c[0].From != tc.Sender {
			t.Fatalf("calls = %+v", c)
		}
		return []types.AccessList{want}, nil
	}
	src = verified.NewSource(memorydb.New(), hinting{be}, nil)
	lists, ok := src.Hints(context.Background(), genesisRef(tc), calls)
	if !ok || len(lists) != 1 || lists[0][0].Address != tc.Store {
		t.Fatalf("hints = %v, %v", lists, ok)
	}
	be.hints = func([]verified.CallHint) ([]types.AccessList, error) { return nil, errors.New("no hints") }
	if lists, ok := src.Hints(context.Background(), genesisRef(tc), calls); ok || lists != nil {
		t.Fatalf("failed hints = %v, %v", lists, ok)
	}
}

func TestPersistCommitsPostState(t *testing.T) {
	tc := testutil.NewChain(1)
	be := &testutil.Backend{C: tc}
	src := verified.NewSource(memorydb.New(), be, openChain(t, tc))
	root := tc.Genesis.Root()
	var post *state.StateDB
	_, err := src.Run(context.Background(), root, genesisRef(tc), 10, func(r *verified.Reader) error {
		sdb, err := state.NewWithReader(root, src.StateDatabase(), r)
		if err != nil {
			return err
		}
		sdb.AddBalance(tc.Sender, uint256.NewInt(7), 0)
		sdb.SetState(tc.Store, common.BigToHash(big.NewInt(1)), common.Hash{0x42})
		sdb.IntermediateRoot(true)
		if err := sdb.Error(); err != nil {
			if r.RecordStateError(err) {
				return nil
			}
			return err
		}
		post = sdb
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	newRoot := post.IntermediateRoot(true)
	if err := src.Persist(post, 1, true); err != nil {
		t.Fatal(err)
	}
	if !src.HasNode(newRoot) {
		t.Fatal("post-state root not cached")
	}
	before := be.Requests
	var got read
	stats, err := src.Run(context.Background(), newRoot, genesisRef(tc), 10, readAll(tc.Store, newRoot, src, &got))
	if err != nil || stats.Rounds != 1 || be.Requests != before {
		t.Fatalf("post-state read: stats %+v, err %v", stats, err)
	}
	if got.slot != (common.Hash{0x42}) {
		t.Fatalf("slot 1 = %x, want 42", got.slot)
	}
}

func TestRecordStateError(t *testing.T) {
	tc := testutil.NewChain(1)
	src := verified.NewSource(memorydb.New(), &testutil.Backend{C: tc}, nil)
	src.Run(context.Background(), tc.Genesis.Root(), genesisRef(tc), 1, func(r *verified.Reader) error {
		if !r.RecordStateError(nil) {
			t.Error("nil error not absorbed")
		}
		if r.RecordStateError(errors.New("disk full")) {
			t.Error("unrelated error absorbed")
		}
		if !r.Misses().Empty() {
			t.Error("misses recorded for unrelated errors")
		}
		if r.Root() != tc.Genesis.Root() {
			t.Error("reader serves another root")
		}
		return nil
	})
}

func TestPrefetchFetchesCodeInline(t *testing.T) {
	tc := testutil.NewChain(1)
	be := &faultyBackend{Backend: &testutil.Backend{C: tc}}
	src := verified.NewSource(memorydb.New(), be, openChain(t, tc))
	src.CoFetchCode = false
	root := tc.Genesis.Root()
	var code []byte
	var eoaSlot common.Hash
	src.Prefetch(context.Background(), root, genesisRef(tc), func(r *verified.Reader) {
		sdb, err := state.NewWithReader(root, src.StateDatabase(), r)
		if err != nil {
			t.Fatal(err)
		}
		code = sdb.GetCode(tc.Store)
		eoaSlot = sdb.GetState(tc.Sender, common.Hash{1})
	})
	if string(code) != string(testutil.StoreCode) || be.codeRequests.Load() != 1 {
		t.Fatalf("code %x after %d code requests", code, be.codeRequests.Load())
	}
	if eoaSlot != (common.Hash{}) {
		t.Fatalf("slot of an account without storage = %x", eoaSlot)
	}
	// Cached code is read locally.
	src.Run(context.Background(), root, genesisRef(tc), 10, func(r *verified.Reader) error {
		got, err := r.Code(tc.Store, crypto.Keccak256Hash(testutil.StoreCode))
		if err != nil || string(got) != string(testutil.StoreCode) {
			t.Fatalf("cached code %x, %v", got, err)
		}
		if n, err := r.CodeSize(tc.Store, crypto.Keccak256Hash(testutil.StoreCode)); err != nil || n != len(testutil.StoreCode) {
			t.Fatalf("code size %d, %v", n, err)
		}
		if got, err := r.Code(tc.Sender, types.EmptyCodeHash); got != nil || err != nil {
			t.Fatalf("empty code %x, %v", got, err)
		}
		return nil
	})
	if be.codeRequests.Load() != 1 {
		t.Fatalf("%d code requests, want 1", be.codeRequests.Load())
	}
}
