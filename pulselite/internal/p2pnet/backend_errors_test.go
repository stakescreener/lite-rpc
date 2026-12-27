package p2pnet

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/protocols/snap"
	"github.com/pulsechainlite/pulselite/internal/testutil"
	"github.com/pulsechainlite/pulselite/internal/verified"
)

// faultyPeer is a fakePeer whose answers can be replaced per request type.
type faultyPeer struct {
	*fakePeer
	account func(root, key common.Hash) (*snap.AccountRangePacket, error)
	storage func(root, account, slot common.Hash) (*snap.StorageRangesPacket, error)
	codes   func(hashes []common.Hash) ([][]byte, error)
	nodes   func(root common.Hash, paths []snap.TrieNodePathSet) ([][]byte, error)
}

func (f *faultyPeer) AccountRange(ctx context.Context, root, key common.Hash) (*snap.AccountRangePacket, error) {
	if f.account != nil {
		return f.account(root, key)
	}
	return f.fakePeer.AccountRange(ctx, root, key)
}

func (f *faultyPeer) StorageRange(ctx context.Context, root, account, slot common.Hash) (*snap.StorageRangesPacket, error) {
	if f.storage != nil {
		return f.storage(root, account, slot)
	}
	return f.fakePeer.StorageRange(ctx, root, account, slot)
}

func (f *faultyPeer) ByteCodes(ctx context.Context, hashes []common.Hash) ([][]byte, error) {
	if f.codes != nil {
		return f.codes(hashes)
	}
	return f.fakePeer.ByteCodes(ctx, hashes)
}

func (f *faultyPeer) TrieNodes(ctx context.Context, root common.Hash, paths []snap.TrieNodePathSet) ([][]byte, error) {
	if f.nodes != nil {
		return f.nodes(root, paths)
	}
	return f.fakePeer.TrieNodes(ctx, root, paths)
}

// genesisBackend serves the test chain's genesis state through peer.
func genesisBackend(tc *testutil.Chain, peer SnapClient) *Backend {
	return &Backend{Node: peer, Parallel: 4, RootOf: func(at verified.BlockRef) (common.Hash, bool) {
		if at.Number == 0 {
			return tc.Genesis.Root(), true
		}
		return common.Hash{}, false
	}}
}

var genesisRef = verified.BlockRef{Number: 0}

func TestBackendUnknownStateRoot(t *testing.T) {
	tc := testutil.NewChain(1)
	b := genesisBackend(tc, &fakePeer{c: tc})
	at := verified.BlockRef{Number: 7}
	_, err := b.Proofs(context.Background(), at, []verified.ProofRequest{{Address: tc.Sender}})
	wantErr(t, err, "unknown state root for block 7")
	_, err = b.TrieNode(context.Background(), at, common.Hash{}, nil)
	wantErr(t, err, "unknown state root for block 7")
	_, err = b.TrieNodesBatch(context.Background(), at, []verified.NodeRequest{{}})
	wantErr(t, err, "unknown state root for block 7")
}

func TestProofsAccountErrors(t *testing.T) {
	tc := testutil.NewChain(1)
	peer := &faultyPeer{fakePeer: &fakePeer{c: tc}}
	b := genesisBackend(tc, peer)
	req := []verified.ProofRequest{{Address: tc.Sender}}

	peer.account = func(_, _ common.Hash) (*snap.AccountRangePacket, error) { return nil, errors.New("no answer") }
	_, err := b.Proofs(context.Background(), genesisRef, req)
	wantErr(t, err, fmt.Sprintf("account %x: no answer", tc.Sender))

	peer.account = func(_, key common.Hash) (*snap.AccountRangePacket, error) {
		return &snap.AccountRangePacket{Accounts: []*snap.AccountData{{Hash: key, Body: []byte{0x01}}}}, nil
	}
	_, err = b.Proofs(context.Background(), genesisRef, req)
	wantErr(t, err, fmt.Sprintf("account %x: bad body: rlp: expected input list for types.SlimAccount", tc.Sender))
}

func TestProofsAbsentAccountHasEmptyStorage(t *testing.T) {
	tc := testutil.NewChain(1)
	peer := &fakePeer{c: tc}
	b := genesisBackend(tc, peer)
	absent := common.HexToAddress("0xabcdef0000000000000000000000000000000001")
	slots := []common.Hash{{1}, {2}}
	res, err := b.Proofs(context.Background(), genesisRef, []verified.ProofRequest{{Address: absent, Slots: slots}})
	if err != nil {
		t.Fatal(err)
	}
	r := res[0]
	if r.Address != absent || r.Balance.ToInt().Sign() != 0 || r.Nonce != 0 ||
		r.CodeHash != types.EmptyCodeHash || r.StorageHash != types.EmptyRootHash || len(r.AccountProof) == 0 {
		t.Fatalf("absent account result = %+v", r)
	}
	if len(r.StorageProof) != 2 {
		t.Fatalf("%d storage results, want 2", len(r.StorageProof))
	}
	for i, s := range r.StorageProof {
		if s.Key != slots[i].Hex() || s.Value.ToInt().Sign() != 0 || len(s.Proof) != 0 {
			t.Fatalf("storage result %d = %+v", i, s)
		}
	}
	if got := peer.requests.Load(); got != 1 {
		t.Fatalf("%d snap requests, want 1 (no storage requests for empty storage)", got)
	}
}

func TestProofsSlotErrors(t *testing.T) {
	tc := testutil.NewChain(1)
	peer := &faultyPeer{fakePeer: &fakePeer{c: tc}}
	b := genesisBackend(tc, peer)
	slot := common.BigToHash(common.Big1)
	slotHash := crypto.Keccak256Hash(slot.Bytes())
	req := []verified.ProofRequest{{Address: tc.Store, Slots: []common.Hash{slot}}}
	cases := []struct {
		name  string
		reply *snap.StorageRangesPacket
		err   error
		want  string
	}{
		{"request failed", nil, errors.New("no answer"), "no answer"},
		{"undecodable value", &snap.StorageRangesPacket{
			Slots: [][]*snap.StorageData{{{Hash: slotHash, Body: []byte{0xb8}}}}, Proof: [][]byte{{0x01}},
		}, nil, "bad value: unexpected EOF"},
		{"forged complete storage", &snap.StorageRangesPacket{
			Slots: [][]*snap.StorageData{{{Hash: slotHash, Body: []byte{0x05}}}},
		}, nil, "complete storage does not match storage root"},
	}
	for _, c := range cases {
		peer.storage = func(_, _, _ common.Hash) (*snap.StorageRangesPacket, error) { return c.reply, c.err }
		_, err := b.Proofs(context.Background(), genesisRef, req)
		if want := fmt.Sprintf("account %x: slot %x: %s", tc.Store, slot, c.want); err == nil || err.Error() != want {
			t.Errorf("%s: err = %v, want %s", c.name, err, want)
		}
	}
}

func TestCodesChunkedAndRetried(t *testing.T) {
	known := map[common.Hash][]byte{}
	var reqs []verified.CodeRequest
	for i := 0; i < 65; i++ {
		c := []byte{0x60, byte(i)}
		h := crypto.Keccak256Hash(c)
		known[h] = c
		reqs = append(reqs, verified.CodeRequest{Hash: h})
	}
	var calls atomic.Int32
	var sizes []int
	peer := &faultyPeer{codes: func(hashes []common.Hash) ([][]byte, error) {
		n := calls.Add(1)
		sizes = append(sizes, len(hashes))
		var out [][]byte
		for i, h := range hashes {
			if n == 1 && i%2 == 0 {
				continue // a size-capped first answer
			}
			out = append(out, known[h])
		}
		return out, nil
	}}
	b := &Backend{Node: peer}
	got, err := b.Codes(context.Background(), genesisRef, reqs)
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range reqs {
		if string(got[i]) != string(known[r.Hash]) {
			t.Fatalf("code %d does not match its hash", i)
		}
	}
	// 64 + 1 hashes, then the 32 the first chunk left out.
	if len(sizes) != 3 || sizes[0] != 64 || sizes[1] != 1 || sizes[2] != 32 {
		t.Fatalf("request sizes = %v, want [64 1 32]", sizes)
	}
}

func TestCodesUnavailable(t *testing.T) {
	var calls atomic.Int32
	peer := &faultyPeer{codes: func([]common.Hash) ([][]byte, error) {
		calls.Add(1)
		return nil, errors.New("no answer")
	}}
	b := &Backend{Node: peer}
	h := crypto.Keccak256Hash([]byte{0x60})
	_, err := b.Codes(context.Background(), genesisRef, []verified.CodeRequest{{Hash: h}})
	wantErr(t, err, fmt.Sprintf("code %x not available from peers", h))
	if got := calls.Load(); got != 4 {
		t.Fatalf("%d requests, want 4 attempts", got)
	}

	// Codes that do not hash to the request are ignored.
	peer.codes = func([]common.Hash) ([][]byte, error) { return [][]byte{{0x61}}, nil }
	_, err = b.Codes(context.Background(), genesisRef, []verified.CodeRequest{{Hash: h}})
	wantErr(t, err, fmt.Sprintf("code %x not available from peers", h))
}

func TestTrieNodePathSet(t *testing.T) {
	tc := testutil.NewChain(1)
	var got []snap.TrieNodePathSet
	peer := &faultyPeer{nodes: func(_ common.Hash, paths []snap.TrieNodePathSet) ([][]byte, error) {
		got = paths
		return [][]byte{{0xc0}, {0xc1}}, nil
	}}
	b := genesisBackend(tc, peer)
	blob, err := b.TrieNode(context.Background(), genesisRef, common.Hash{}, []byte{1, 2, 3})
	if err != nil {
		t.Fatal(err)
	}
	if string(blob) != "\xc0" {
		t.Fatalf("node = %x, want the first node", blob)
	}
	if len(got) != 1 || len(got[0]) != 1 || string(got[0][0]) != "\x11\x23" {
		t.Fatalf("account path set = %x", got)
	}
	owner := common.Hash{9}
	if _, err := b.TrieNode(context.Background(), genesisRef, owner, []byte{1, 2}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got[0]) != 2 || common.BytesToHash(got[0][0]) != owner || string(got[0][1]) != "\x00\x12" {
		t.Fatalf("storage path set = %x", got)
	}

	peer.nodes = func(common.Hash, []snap.TrieNodePathSet) ([][]byte, error) { return nil, errors.New("no answer") }
	_, err = b.TrieNode(context.Background(), genesisRef, common.Hash{}, nil)
	wantErr(t, err, "no answer")
}

// pathRecorder serves trie nodes by compact path and records every request.
type pathRecorder struct {
	mu    sync.Mutex
	sets  [][]snap.TrieNodePathSet
	blobs map[string][]byte // owner (or "") + compact path -> node
	skip  map[string]bool   // paths left out of the first answer
	err   error
}

func (r *pathRecorder) serve(_ common.Hash, paths []snap.TrieNodePathSet) ([][]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	first := len(r.sets) == 0
	r.sets = append(r.sets, paths)
	if r.err != nil {
		return nil, r.err
	}
	var out [][]byte
	for _, set := range paths {
		owner, ps := "", set
		if len(set) > 1 {
			owner, ps = string(set[0]), set[1:]
		}
		for _, p := range ps {
			k := owner + string(p)
			if first && r.skip[k] {
				out = append(out, nil)
				continue
			}
			out = append(out, r.blobs[k])
		}
	}
	return out, nil
}

// paths returns every requested path, as owner prefix + compact path.
func (r *pathRecorder) paths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, call := range r.sets {
		for _, set := range call {
			owner, ps := "", set
			if len(set) > 1 {
				owner, ps = string(set[0]), set[1:]
			}
			for _, p := range ps {
				out = append(out, owner+string(p))
			}
		}
	}
	sort.Strings(out)
	return out
}

func TestTrieNodesBatchAsksForKeyPaths(t *testing.T) {
	tc := testutil.NewChain(1)
	rec := &pathRecorder{}
	b := genesisBackend(tc, &faultyPeer{nodes: rec.serve})
	key := common.Hash{0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc}.Bytes()
	owner := common.Hash{9}
	_, err := b.TrieNodesBatch(context.Background(), genesisRef, []verified.NodeRequest{
		{Path: []byte{1}, Keys: [][]byte{key}},
		{Owner: owner, Path: []byte{1, 2}, Keys: [][]byte{key}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	kn := keyNibbles(key)
	for l := 1; l <= 11; l++ { // the node and ten deeper account-trie levels
		want = append(want, string(compactPath(kn[:l])))
	}
	want = append(want, string(owner.Bytes())+string(compactPath([]byte{1, 2})))
	for l := 3; l <= 10; l++ { // eight deeper storage-trie levels
		want = append(want, string(owner.Bytes())+string(compactPath(kn[:l])))
	}
	sort.Strings(want)
	got := rec.paths()
	if len(got) != len(want) {
		t.Fatalf("%d paths requested, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("path %d = %x, want %x", i, got[i], want[i])
		}
	}
	// Account paths go one per set; storage paths share one set per owner.
	sets := rec.sets[0]
	storageSets := 0
	for _, s := range sets {
		if len(s) > 1 {
			storageSets++
			if len(s) != 10 {
				t.Fatalf("storage set has %d entries, want owner plus 9 paths", len(s))
			}
		}
	}
	if len(sets) != 12 || storageSets != 1 {
		t.Fatalf("%d sets (%d storage), want 11 account sets and 1 storage set", len(sets), storageSets)
	}
}

func TestTrieNodesBatchSplitsLargeRequests(t *testing.T) {
	tc := testutil.NewChain(1)
	rec := &pathRecorder{}
	b := genesisBackend(tc, &faultyPeer{nodes: rec.serve})
	owner := common.Hash{9}
	var reqs []verified.NodeRequest
	for i := 0; i < 200; i++ { // 200 storage paths of one account
		reqs = append(reqs, verified.NodeRequest{Owner: owner, Path: []byte{byte(i >> 4), byte(i & 0xf)}})
	}
	for i := 0; i < 400; i++ { // 400 account paths
		reqs = append(reqs, verified.NodeRequest{Path: []byte{byte(i >> 8), byte(i >> 4 & 0xf), byte(i & 0xf)}})
	}
	if _, err := b.TrieNodesBatch(context.Background(), genesisRef, reqs); err != nil {
		t.Fatal(err)
	}
	if got := len(rec.paths()); got != 600 {
		t.Fatalf("%d paths requested, want 600", got)
	}
	var storageSets []int
	maxPaths := 0
	for _, call := range rec.sets {
		paths := 0
		for _, s := range call {
			if len(s) > 1 {
				storageSets = append(storageSets, len(s)-1)
				paths += len(s) - 1
			} else {
				paths++
			}
		}
		maxPaths = max(maxPaths, paths)
	}
	sort.Ints(storageSets)
	if len(storageSets) != 2 || storageSets[0] != 72 || storageSets[1] != 128 {
		t.Fatalf("storage sets of %v paths, want [72 128]", storageSets)
	}
	if len(rec.sets) != 2 || maxPaths > 384 {
		t.Fatalf("%d requests, largest %d paths; want 2 requests of at most 384 paths", len(rec.sets), maxPaths)
	}
}

func TestTrieNodesBatchRetriesMissingNodes(t *testing.T) {
	tc := testutil.NewChain(1)
	nodeA, nodeB := []byte{0xc1, 0x0a}, []byte{0xc1, 0x0b}
	pathA, pathB := []byte{1}, []byte{2}
	keyA, keyB := common.Hash{0x1f}.Bytes(), common.Hash{0x2f}.Bytes()
	rec := &pathRecorder{
		blobs: map[string][]byte{string(compactPath(pathA)): nodeA, string(compactPath(pathB)): nodeB},
		skip:  map[string]bool{string(compactPath(pathA)): true},
	}
	b := genesisBackend(tc, &faultyPeer{nodes: rec.serve})
	reqs := []verified.NodeRequest{
		{Path: pathA, Hash: crypto.Keccak256Hash(nodeA), Keys: [][]byte{keyA}},
		{Path: pathB, Hash: crypto.Keccak256Hash(nodeB), Keys: [][]byte{keyB}},
	}
	got, err := b.TrieNodesBatch(context.Background(), genesisRef, reqs)
	if err != nil {
		t.Fatal(err)
	}
	if string(got[reqs[0].Hash]) != string(nodeA) || string(got[reqs[1].Hash]) != string(nodeB) || len(got) != 2 {
		t.Fatalf("got %d nodes, want both requested nodes", len(got))
	}
	if len(rec.sets) != 2 || len(rec.sets[1]) != 1 || string(rec.sets[1][0][0]) != string(compactPath(pathA)) {
		t.Fatalf("retry asked for %x, want only the missing path", rec.sets[len(rec.sets)-1])
	}

	// When nothing was served there is no second pass.
	rec = &pathRecorder{skip: rec.skip, blobs: map[string][]byte{}}
	b.Node = &faultyPeer{nodes: rec.serve}
	got, err = b.TrieNodesBatch(context.Background(), genesisRef, reqs)
	if err != nil || len(got) != 0 || len(rec.sets) != 1 {
		t.Fatalf("got %d nodes, err %v, %d requests; want none, nil, 1", len(got), err, len(rec.sets))
	}

	// A failed request yields no nodes and no error.
	rec = &pathRecorder{err: errors.New("no answer")}
	b.Node = &faultyPeer{nodes: rec.serve}
	got, err = b.TrieNodesBatch(context.Background(), genesisRef, reqs)
	if err != nil || len(got) != 0 {
		t.Fatalf("got %d nodes, err %v; want none, nil", len(got), err)
	}
}

// State that no peer can have any more is not asked for: empty answers would
// count against good peers.
func TestTooOldStateIsNotRequested(t *testing.T) {
	old := true
	b := &Backend{Node: nil, // a request would panic
		RootOf: func(verified.BlockRef) (common.Hash, bool) { return common.Hash{1}, true },
		TooOld: func(verified.BlockRef) bool { return old }}
	ctx := context.Background()
	_, err := b.Proofs(ctx, genesisRef, []verified.ProofRequest{{}})
	wantErr(t, err, errTooOld.Error())
	_, err = b.TrieNode(ctx, genesisRef, common.Hash{}, nil)
	wantErr(t, err, errTooOld.Error())
	_, err = b.TrieNodesBatch(ctx, genesisRef, []verified.NodeRequest{{}})
	wantErr(t, err, errTooOld.Error())
	old = false
	if _, err := b.stateRoot(genesisRef); err != nil {
		t.Fatal(err)
	}
}
