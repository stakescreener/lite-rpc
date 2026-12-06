package testutil

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/pulsechainlite/pulselite/internal/verified"
)

// dropNodes removes proof nodes from the database: the root node, or every
// node below it. It reopens the trie database so nothing is left in memory.
func dropNodes(c *Chain, nodes []hexutil.Bytes, root common.Hash, below bool) {
	for _, n := range nodes {
		if hash := crypto.Keccak256Hash(n); (hash != root) == below {
			rawdb.DeleteLegacyTrieNode(c.DB, hash)
		}
	}
	c.TrieDB = triedb.NewDatabase(c.DB, triedb.HashDefaults)
}

// The backend reports missing state. It must not answer as if the state were
// empty, because tests would then pass on wrong data.
func TestBackendMissingState(t *testing.T) {
	for _, tc := range []struct {
		name           string
		storage, below bool
	}{
		{"state root", false, false},
		{"account node", false, true},
		{"storage root", true, false},
		{"storage node", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewChain(1)
			be := &Backend{C: c}
			at := verified.BlockRef{Hash: c.Genesis.Hash()}
			reqs := []verified.ProofRequest{{Address: c.Store, Slots: []common.Hash{common.BigToHash(common.Big1)}}}
			res, err := be.Proofs(context.Background(), at, reqs)
			if err != nil {
				t.Fatal(err)
			}
			if tc.storage {
				dropNodes(c, res[0].StorageProof[0].Proof, res[0].StorageHash, tc.below)
			} else {
				dropNodes(c, res[0].AccountProof, c.Genesis.Root(), tc.below)
			}
			if _, err := be.Proofs(context.Background(), at, reqs); err == nil {
				t.Fatal("no error for missing state")
			}
		})
	}
}

func TestBackendUnknownBlock(t *testing.T) {
	be := &Backend{C: NewChain(1)}
	if _, err := be.Codes(context.Background(), verified.BlockRef{Hash: common.Hash{1}}, nil); err == nil {
		t.Fatal("codes at an unknown block returned no error")
	}
}

func TestStateUnknownRootPanics(t *testing.T) {
	c := NewChain(1)
	defer func() {
		if recover() == nil {
			t.Fatal("no panic for an unknown root")
		}
	}()
	c.State(types.EmptyCodeHash)
}
