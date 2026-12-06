package verified_test

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/pulsechainlite/pulselite/internal/testutil"
	"github.com/pulsechainlite/pulselite/internal/verified"
)

// pathNodes returns every account trie node on the path of hashed key.
func pathNodes(tr *trie.Trie, key []byte) (map[common.Hash][]byte, error) {
	db := memorydb.New()
	if err := tr.Prove(key, db); err != nil {
		return nil, err
	}
	out := map[common.Hash][]byte{}
	it := db.NewIterator(nil, nil)
	for it.Next() {
		out[common.BytesToHash(it.Key())] = common.CopyBytes(it.Value())
	}
	it.Release()
	return out, nil
}

// nodeBackend answers trie node batches with every node on each requested
// key's path, plus one extra blob that is not part of the trie.
type nodeBackend struct {
	*testutil.Backend
	extra []byte
}

func (b *nodeBackend) TrieNodesBatch(_ context.Context, at verified.BlockRef, reqs []verified.NodeRequest) (map[common.Hash][]byte, error) {
	tr, err := trie.New(trie.StateTrieID(b.C.Header(at.Hash).Root), b.C.TrieDB)
	if err != nil {
		return nil, err
	}
	out := map[common.Hash][]byte{crypto.Keccak256Hash(b.extra): b.extra}
	for _, r := range reqs {
		for _, k := range r.Keys {
			nodes, err := pathNodes(tr, k)
			if err != nil {
				return nil, err
			}
			for h, blob := range nodes {
				out[h] = blob
			}
		}
	}
	return out, nil
}

// A trie node batch stores the requested node and the returned nodes it
// links to by hash. A returned blob that no requested node links to is not
// stored, so a peer cannot fill the cache with unrelated data.
func TestNodeBatchStoresOnlyLinkedNodes(t *testing.T) {
	tc := testutil.NewChain(2)
	blk := tc.Blocks[1]
	at := verified.BlockRef{Hash: blk.Hash(), Number: blk.NumberU64()}
	tr, err := trie.New(trie.StateTrieID(blk.Root()), tc.TrieDB)
	if err != nil {
		t.Fatal(err)
	}
	want, err := pathNodes(tr, crypto.Keccak256(tc.Sender.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if len(want) < 3 {
		t.Fatalf("account path has %d nodes, want a deeper trie", len(want))
	}
	// Only the root is cached, so the lookup stops one level below it and
	// that node is fetched by path.
	kv := memorydb.New()
	rawdb.WriteLegacyTrieNode(kv, blk.Root(), want[blk.Root()])
	extra := []byte("a blob that is not a node of this trie")
	src := verified.NewSource(kv, &nodeBackend{Backend: &testutil.Backend{C: tc}, extra: extra}, nil)
	if err := src.PrefetchAccounts(context.Background(), blk.Root(), at, []common.Address{tc.Sender}); err != nil {
		t.Fatal(err)
	}
	for h := range want {
		if !src.HasNode(h) {
			t.Errorf("path node %x not stored", h)
		}
	}
	if src.HasNode(crypto.Keccak256Hash(extra)) {
		t.Errorf("unrequested blob %x stored", crypto.Keccak256Hash(extra))
	}
}
