package proof

import (
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/holiman/uint256"
)

// leafTrie returns the root of a trie with one value, and its proof.
func leafTrie(t *testing.T, key, val []byte) (common.Hash, []hexutil.Bytes) {
	t.Helper()
	tr := trie.NewEmpty(triedb.NewDatabase(rawdb.NewMemoryDatabase(), nil))
	tr.MustUpdate(crypto.Keccak256(key), val)
	root, db := tr.Hash(), memorydb.New()
	if err := tr.Prove(crypto.Keccak256(key), db); err != nil {
		t.Fatal(err)
	}
	node, err := db.Get(root.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return root, []hexutil.Bytes{node}
}

// A proven slot value that is not valid RLP is refused.
func TestMalformedSlotValue(t *testing.T) {
	addr, slot := common.Address{1}, common.Hash{2}
	// 0x83 announces three bytes, but only one follows.
	storageRoot, slotProof := leafTrie(t, slot.Bytes(), []byte{0x83, 0x01})
	acc, err := rlp.EncodeToBytes(&types.StateAccount{Balance: new(uint256.Int), Root: storageRoot, CodeHash: types.EmptyCodeHash.Bytes()})
	if err != nil {
		t.Fatal(err)
	}
	root, accProof := leafTrie(t, addr.Bytes(), acc)
	v, err := VerifyAccount(root, addr, &AccountResult{
		Address: addr, AccountProof: accProof, Balance: (*hexutil.Big)(new(big.Int)),
		CodeHash: types.EmptyCodeHash, StorageHash: storageRoot,
		StorageProof: []StorageResult{{Key: slot.Hex(), Value: (*hexutil.Big)(new(big.Int)), Proof: slotProof}},
	})
	if v != nil || err == nil || !strings.HasPrefix(err.Error(), "decode slot ") {
		t.Fatalf("got %v, %v, want a slot decode error", v, err)
	}
}
