package verified_test

import (
	"context"
	"math/big"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/pulsechainlite/pulselite/internal/testutil"
	"github.com/pulsechainlite/pulselite/internal/verified"
)

func TestPrefetchResolvesHeaderInline(t *testing.T) {
	tc := testutil.NewChain(1)
	ch := openChain(t, tc)
	src := verified.NewSource(memorydb.New(), &testutil.Backend{C: tc}, ch)
	want := tc.Blocks[0].Hash()
	n := src.Prefetch(context.Background(), tc.Genesis.Root(), genesisRef(tc), func(r *verified.Reader) {
		if h := r.ResolveHeader(want, 1); h == nil || h.Hash() != want {
			t.Errorf("header = %v, want block 1", h)
		}
		if !r.Misses().Empty() {
			t.Errorf("misses = %s, want none", r.Misses())
		}
	})
	if n != 1 || ch.Header(want) == nil {
		t.Fatalf("%d inline fetches, want 1 and the header in the chain", n)
	}
}

// Without co-fetching, code is a miss of its own and arrives in a later round.
func TestRunFetchesCodeInOwnRound(t *testing.T) {
	tc := testutil.NewChain(1)
	be := &faultyBackend{Backend: &testutil.Backend{C: tc}}
	src := verified.NewSource(memorydb.New(), be, openChain(t, tc))
	src.CoFetchCode = false
	var code []byte
	stats, err := src.Run(context.Background(), tc.Genesis.Root(), genesisRef(tc), 10, func(r *verified.Reader) error {
		var err error
		code, err = r.Code(tc.Store, crypto.Keccak256Hash(testutil.StoreCode))
		return err
	})
	if err != nil || string(code) != string(testutil.StoreCode) {
		t.Fatalf("code = %x, %v", code, err)
	}
	if stats.Rounds != 2 || be.codeRequests.Load() != 1 {
		t.Fatalf("%d rounds and %d code requests, want 2 and 1", stats.Rounds, be.codeRequests.Load())
	}
}

// oneNode answers each bulk request with only the requested nodes, not with
// the deeper nodes on the way to each key.
type oneNode struct {
	*testutil.Backend
	calls atomic.Int32
}

func (b *oneNode) TrieNodesBatch(_ context.Context, _ verified.BlockRef, reqs []verified.NodeRequest) (map[common.Hash][]byte, error) {
	b.calls.Add(1)
	out := map[common.Hash][]byte{}
	for _, r := range reqs {
		out[r.Hash] = rawdb.ReadLegacyTrieNode(b.C.DB, r.Hash)
	}
	return out, nil
}

// The second pass requests what the first pass could not see yet.
func TestPrefetchHintedSecondPass(t *testing.T) {
	tc := testutil.NewChain(1)
	be := &oneNode{Backend: &testutil.Backend{C: tc}}
	src := verified.NewSource(memorydb.New(), be, openChain(t, tc))
	root, ref := tc.Genesis.Root(), genesisRef(tc)
	if err := src.PrefetchAccounts(context.Background(), root, ref, []common.Address{tc.Store}); err != nil {
		t.Fatal(err)
	}
	before := be.calls.Load()
	n, err := src.PrefetchHinted(context.Background(), root, ref, nil,
		[]types.AccessList{{{Address: tc.Store, StorageKeys: []common.Hash{common.BigToHash(big.NewInt(1))}}}})
	if err != nil {
		t.Fatal(err)
	}
	// The storage root in the first pass, then one node below it.
	if calls := be.calls.Load() - before; n != 2 || calls != 2 {
		t.Fatalf("fetched %d nodes in %d calls, want 2 in 2", n, calls)
	}
}

// lossyKV drops its batch writes but reports success.
type lossyKV struct{ *memorydb.Database }

type droppedBatch struct{ ethdb.Batch }

func (droppedBatch) Write() error { return nil }

func (kv lossyKV) NewBatch() ethdb.Batch { return droppedBatch{kv.Database.NewBatch()} }

// If the cache loses the nodes of a successful fetch, the account is a miss,
// not an absent account.
func TestInlineFetchLostByCache(t *testing.T) {
	tc := testutil.NewChain(1)
	src := verified.NewSource(lossyKV{memorydb.New()}, &testutil.Backend{C: tc}, openChain(t, tc))
	src.CoFetchCode = false
	n := src.Prefetch(context.Background(), tc.Genesis.Root(), genesisRef(tc), func(r *verified.Reader) {
		if acc, err := r.Account(tc.Sender); acc != nil || err != nil {
			t.Errorf("account = %v, %v", acc, err)
		}
		if got := r.Misses().Count(); got != 1 {
			t.Errorf("%d misses, want 1", got)
		}
	})
	if n != 1 {
		t.Fatalf("%d inline fetches, want 1", n)
	}
}

func TestFetchProofsWriteFails(t *testing.T) {
	tc := testutil.NewChain(1)
	kv := memorydb.New()
	src := verified.NewSource(kv, &testutil.Backend{C: tc}, openChain(t, tc))
	kv.Close()
	err := src.PrefetchAccounts(context.Background(), tc.Genesis.Root(), genesisRef(tc), []common.Address{tc.Sender})
	if err == nil {
		t.Fatal("a failed cache write returned no error")
	}
}

func TestRPCBackendHeadersCancelled(t *testing.T) {
	tc := testutil.NewChain(1)
	be, _ := upstreamBackend(t, tc)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if hs, err := be.HeadersByHash(ctx, []common.Hash{tc.Genesis.Hash()}); err == nil {
		t.Fatalf("headers = %v, want an error", hs)
	}
}
