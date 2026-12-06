package verified

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie/trienode"
	"github.com/holiman/uint256"
	"github.com/pulsechainlite/pulselite/internal/proof"
)

var errStub = errors.New("stub upstream down")

// stubBackend records proof requests and fails them all.
type stubBackend struct{ proofs []ProofRequest }

func (b *stubBackend) Proofs(_ context.Context, _ BlockRef, reqs []ProofRequest) ([]*proof.AccountResult, error) {
	b.proofs = append(b.proofs, reqs...)
	return nil, errStub
}

func (b *stubBackend) Codes(context.Context, BlockRef, []CodeRequest) ([][]byte, error) {
	return nil, errStub
}

func (b *stubBackend) HeadersByHash(context.Context, []common.Hash) ([]*types.Header, error) {
	return nil, errStub
}

// nodeStub also answers bulk trie node requests.
type nodeStub struct {
	stubBackend
	nodes    map[common.Hash][]byte
	nodesErr error
}

func (b *nodeStub) TrieNodesBatch(context.Context, BlockRef, []NodeRequest) (map[common.Hash][]byte, error) {
	return b.nodes, b.nodesErr
}

func encode(t *testing.T, v any) []byte {
	t.Helper()
	enc, err := rlp.EncodeToBytes(v)
	if err != nil {
		t.Fatal(err)
	}
	return enc
}

// shortNode encodes a leaf or extension node; val is its raw RLP value.
func shortNode(t *testing.T, key []byte, leaf bool, val []byte) []byte {
	t.Helper()
	return encode(t, []rlp.RawValue{encode(t, hexToCompact(key, leaf)), val})
}

func TestReconstructSibling(t *testing.T) {
	val := encode(t, bytes.Repeat([]byte{0xab}, 40))
	child := shortNode(t, []byte{3, 4}, true, val)
	childHash := crypto.Keccak256Hash(child)
	ext := shortNode(t, []byte{1, 2}, false, encode(t, childHash))
	full := encode(t, make([][]byte, 17))
	sibling := shortNode(t, []byte{4}, true, val)

	for _, c := range []struct {
		name      string
		root      []byte
		rest      [][]byte
		key, path []byte
		want      []byte // the rebuilt node, nil if it cannot be rebuilt
	}{
		{"leaf below an extension", ext, [][]byte{child}, []byte{1, 2, 7}, []byte{1, 2, 3}, sibling},
		{"extension child not in the proof", ext, nil, []byte{1, 2, 7}, []byte{1, 2, 3}, nil},
		{"extension leaves the key", ext, [][]byte{child}, []byte{1, 9, 7}, []byte{1, 9, 3}, nil},
		{"key shorter than the extension", ext, [][]byte{child}, []byte{1}, []byte{1, 2, 3}, nil},
		{"sibling was a full node", ext, nil, []byte{1, 7}, []byte{1, 2}, nil},
		{"rebuilt node has another hash", child, nil, []byte{7}, []byte{3}, nil},
		{"leaf off the path", child, nil, []byte{7}, []byte{5}, nil},
		{"branch without the child", full, nil, []byte{7}, []byte{3}, nil},
		{"branch at the end of the key", full, nil, nil, []byte{3}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			nodes := map[common.Hash][]byte{crypto.Keccak256Hash(c.root): c.root}
			for _, n := range c.rest {
				nodes[crypto.Keccak256Hash(n)] = n
			}
			want := common.Hash{1}
			if c.want != nil {
				want = crypto.Keccak256Hash(c.want)
			}
			got, err := reconstructSibling(crypto.Keccak256Hash(c.root), nodes, c.key, c.path, want)
			if c.want == nil {
				if err != errNoSibling || got != nil {
					t.Fatalf("got %x, %v, want %v", got, err, errNoSibling)
				}
				return
			}
			if err != nil || !bytes.Equal(got, c.want) {
				t.Fatalf("got %x, %v, want %x", got, err, c.want)
			}
		})
	}
}

// proofStub answers every proof request with the same account proof.
type proofStub struct {
	stubBackend
	node []byte
}

func (b *proofStub) Proofs(context.Context, BlockRef, []ProofRequest) ([]*proof.AccountResult, error) {
	return []*proof.AccountResult{{AccountProof: []hexutil.Bytes{b.node}}}, nil
}

// accountSibling returns a missing sibling next to the path of addr.
func accountSibling(addr common.Address) sibling {
	nib := crypto.Keccak256(addr.Bytes())[0] >> 4
	return sibling{path: []byte{(nib + 1) % 16}, hash: common.Hash{1}}
}

func TestResolveFromPostStateFails(t *testing.T) {
	addr := common.Address{1}
	sb := accountSibling(addr)

	t.Run("cancelled while the upstream fails", func(t *testing.T) {
		be := &stubBackend{}
		s := NewSource(memorydb.New(), be, nil)
		r := s.newReader(common.Hash{})
		r.owners[crypto.Keccak256Hash(addr.Bytes())] = addr
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if s.resolveFromPostState(ctx, &PostState{}, r, sb, sb.hash) {
			t.Fatal("resolved without a proof")
		}
		if len(be.proofs) != 1 {
			t.Fatalf("%d proof requests after cancellation, want 1", len(be.proofs))
		}
	})

	t.Run("proof of another state", func(t *testing.T) {
		kv := memorydb.New()
		s := NewSource(kv, &proofStub{node: []byte{0xc0}}, nil)
		r := s.newReader(common.Hash{})
		r.owners[crypto.Keccak256Hash(addr.Bytes())] = addr
		if s.resolveFromPostState(context.Background(), &PostState{Root: common.Hash{2}}, r, sb, sb.hash) {
			t.Fatal("resolved from a proof of another state")
		}
		if kv.Len() != 0 {
			t.Fatalf("%d nodes stored, want none", kv.Len())
		}
	})
}

// accountLeaf is a one-leaf account trie with val as the value of addr.
func accountLeaf(t *testing.T, addr common.Address, val []byte) (common.Hash, []byte) {
	t.Helper()
	node := shortNode(t, keybytesToHex(crypto.Keccak256(addr.Bytes())), true, encode(t, val))
	return crypto.Keccak256Hash(node), node
}

func TestPostAccountDamaged(t *testing.T) {
	addr := common.Address{1}
	root, node := accountLeaf(t, addr, []byte{0x01})
	s := NewSource(memorydb.New(), nil, nil)
	if _, err := s.postAccount(root, addr, map[common.Hash][]byte{root: node}); err == nil || err == errNoSibling {
		t.Fatalf("err = %v, want a decode error", err)
	}
}

// A cached account that does not decode is an error. It must not read as an
// absent account or as an empty slot.
func TestReaderDamagedAccount(t *testing.T) {
	addr := common.Address{1}
	root, node := accountLeaf(t, addr, []byte{0x01})
	s := NewSource(memorydb.New(), &stubBackend{}, nil)
	rawdb.WriteLegacyTrieNode(s.kv, root, node)
	r := s.newReader(root)
	if acc, err := r.Account(addr); err == nil || acc != nil {
		t.Fatalf("account = %v, %v, want an error", acc, err)
	}
	if v, err := r.Storage(addr, common.Hash{2}); err == nil {
		t.Fatalf("slot = %x, want an error", v)
	}
	if !r.misses.Empty() {
		t.Fatalf("misses = %s, want none", r.misses)
	}
}

func TestReaderDamagedSlot(t *testing.T) {
	addr, slot := common.Address{1}, common.Hash{2}
	// 0x83 announces three bytes, but only one follows.
	slotNode := shortNode(t, keybytesToHex(crypto.Keccak256(slot.Bytes())), true, encode(t, []byte{0x83, 0x01}))
	acc := &types.StateAccount{Balance: new(uint256.Int), Root: crypto.Keccak256Hash(slotNode), CodeHash: types.EmptyCodeHash.Bytes()}
	root, node := accountLeaf(t, addr, encode(t, acc))
	s := NewSource(memorydb.New(), &stubBackend{}, nil)
	rawdb.WriteLegacyTrieNode(s.kv, root, node)
	rawdb.WriteLegacyTrieNode(s.kv, acc.Root, slotNode)
	r := s.newReader(root)
	if v, err := r.Storage(addr, slot); err == nil {
		t.Fatalf("slot = %x, want an error", v)
	}
	if !r.misses.Empty() {
		t.Fatalf("misses = %s, want none", r.misses)
	}
}

func TestFindPreimageNoMatch(t *testing.T) {
	s := NewSource(memorydb.New(), nil, nil)
	// 16 marks the end of a key. It is not a nibble, so no hash matches it.
	if key, ok := s.findPreimage(common.Hash{}, []byte{16}, 20); ok {
		t.Fatalf("found %x", key)
	}
}

func TestFetchSiblings(t *testing.T) {
	addr := common.Address{1}
	owner := crypto.Keccak256Hash(addr.Bytes())
	for _, c := range []struct {
		name  string
		owner common.Hash
		known bool
		want  string
	}{
		{"account trie too deep", common.Hash{}, false, "account trie path 0102"},
		{"unknown storage owner", owner, false, "unknown storage owner"},
		{"storage trie too deep", owner, true, "path 0102"},
	} {
		t.Run(c.name, func(t *testing.T) {
			be := &stubBackend{}
			s := NewSource(memorydb.New(), be, nil)
			s.SiblingDepth = 1
			r := s.newReader(common.Hash{})
			if c.known {
				r.owners[owner] = addr
			}
			r.misses.addSibling(c.owner, []byte{1, 2}, common.Hash{3})
			_, err := s.fetch(context.Background(), r.root, BlockRef{}, r)
			if !errors.Is(err, ErrSiblingUnresolvable) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %v with %q", err, ErrSiblingUnresolvable, c.want)
			}
			if len(be.proofs) != 0 {
				t.Fatalf("requested proofs %v", be.proofs)
			}
		})
	}

	t.Run("already cached", func(t *testing.T) {
		be := &stubBackend{}
		s := NewSource(memorydb.New(), be, nil)
		node := []byte("cached node")
		hash := crypto.Keccak256Hash(node)
		rawdb.WriteLegacyTrieNode(s.kv, hash, node)
		r := s.newReader(common.Hash{})
		r.misses.addSibling(common.Hash{}, []byte{1, 2}, hash)
		if n, err := s.fetch(context.Background(), r.root, BlockRef{}, r); n != 0 || err != nil || len(be.proofs) != 0 {
			t.Fatalf("fetched %d, %v, proofs %v; want nothing", n, err, be.proofs)
		}
	})
}

// When the bulk node request fails, the same accounts and slots are requested
// with key proofs.
func TestFetchFallsBackToProofs(t *testing.T) {
	be := &nodeStub{nodesErr: errStub}
	s := NewSource(memorydb.New(), be, nil)
	r := s.newReader(common.Hash{})
	a, b, slot := common.Address{1}, common.Address{2}, common.Hash{3}
	r.misses.addAccount(a, &sibling{path: []byte{1}, hash: common.Hash{4}})
	r.misses.addSlot(b, slot, &sibling{owner: common.Hash{5}, path: []byte{1}, hash: common.Hash{6}})
	if n, err := s.fetch(context.Background(), r.root, BlockRef{}, r); n != 0 || !errors.Is(err, errStub) {
		t.Fatalf("fetched %d, %v, want the proof error", n, err)
	}
	got := map[common.Address][]common.Hash{}
	for _, req := range be.proofs {
		got[req.Address] = req.Slots
	}
	if len(be.proofs) != 2 || len(got[a]) != 0 || len(got[b]) != 1 || got[b][0] != slot {
		t.Fatalf("proof requests = %+v", be.proofs)
	}
	if _, ok := got[a]; !ok {
		t.Fatalf("no proof request for %s", a)
	}
}

func TestFetchNodesWriteFails(t *testing.T) {
	node := []byte("node")
	hash := crypto.Keccak256Hash(node)
	kv := memorydb.New()
	s := NewSource(kv, &nodeStub{nodes: map[common.Hash][]byte{hash: node}}, nil)
	kv.Close()
	r := s.newReader(common.Hash{})
	r.misses.addAccount(common.Address{1}, &sibling{path: []byte{1}, hash: hash})
	if _, err := s.fetch(context.Background(), r.root, BlockRef{}, r); err == nil {
		t.Fatal("a failed cache write returned no error")
	}
}

// changedState returns a state on the empty root with one new account.
func changedState(t *testing.T, s *Source) *state.StateDB {
	t.Helper()
	sdb, err := state.New(types.EmptyRootHash, s.StateDatabase())
	if err != nil {
		t.Fatal(err)
	}
	sdb.AddBalance(common.Address{1}, uint256.NewInt(1), 0)
	return sdb
}

func TestPersistWriteFails(t *testing.T) {
	kv := memorydb.New()
	s := NewSource(kv, nil, nil)
	sdb := changedState(t, s)
	kv.Close()
	if err := s.Persist(sdb, 1, true); err == nil {
		t.Fatal("a failed commit returned no error")
	}
}

// Nodes that a commit leaves behind are dropped once they pass 64 MiB.
func TestPersistRecyclesTrieDB(t *testing.T) {
	s := NewSource(memorydb.New(), nil, nil)
	before := s.trieDB()
	if err := s.Persist(changedState(t, s), 1, true); err != nil {
		t.Fatal(err)
	}
	if s.trieDB() != before {
		t.Fatal("trie database recycled without leftover nodes")
	}

	// A leaf that no committed root refers to.
	big := shortNode(t, []byte{1}, true, encode(t, make([]byte, 65<<20)))
	set := trienode.NewNodeSet(common.Hash{9})
	set.AddNode([]byte{1}, trienode.NewNodeWithPrev(crypto.Keccak256Hash(big), big, nil))
	if err := before.Update(common.Hash{7}, types.EmptyRootHash, 1, trienode.NewWithNodeSet(set), nil); err != nil {
		t.Fatal(err)
	}
	sdb := changedState(t, s)
	sdb.AddBalance(common.Address{2}, uint256.NewInt(2), 0)
	root := sdb.IntermediateRoot(true)
	if err := s.Persist(sdb, 2, true); err != nil {
		t.Fatal(err)
	}
	if s.trieDB() == before {
		t.Fatal("trie database not recycled")
	}
	if !s.HasNode(root) {
		t.Fatal("the committed root is not in the cache")
	}
}
