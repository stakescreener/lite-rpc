package proof

import (
	"errors"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/triedb"
)

// withStorage returns a fixture entry with non-empty storage and a slot proof.
func withStorage(t *testing.T, f *fixture) (common.Address, *AccountResult) {
	t.Helper()
	for _, e := range f.Entries {
		if e.Result.StorageHash != types.EmptyRootHash && len(e.Result.StorageProof) > 0 && len(e.Result.StorageProof[0].Proof) > 0 {
			return e.Address, e.Result
		}
	}
	t.Fatal("fixture has no account with storage proofs")
	return common.Address{}, nil
}

func TestVerifyAccountRejectsBadInput(t *testing.T) {
	f := loadFixture(t)
	root := f.Header.Root
	if _, err := VerifyAccount(root, common.Address{}, nil); err == nil || err.Error() != "nil proof result" {
		t.Fatalf("nil result: %v", err)
	}
	addr, good := withStorage(t, f)

	r := cloneResult(good)
	r.StorageProof[0].Key = "0xzz"
	if _, err := VerifyAccount(root, addr, r); err == nil || err.Error() != `invalid storage key "zz": invalid hex string` {
		t.Fatalf("bad key: %v", err)
	}

	slot, _ := ParseStorageKey(good.StorageProof[0].Key)
	r = cloneResult(good)
	r.StorageProof[0].Value = (*hexutil.Big)(big.NewInt(-1))
	if _, err := VerifyAccount(root, addr, r); err == nil || err.Error() != fmt.Sprintf("storage value out of range for slot %x", slot) {
		t.Fatalf("negative value: %v", err)
	}
	r = cloneResult(good)
	r.StorageProof[0].Value = (*hexutil.Big)(new(big.Int).Lsh(big.NewInt(1), 256))
	if _, err := VerifyAccount(root, addr, r); err == nil || err.Error() != fmt.Sprintf("storage value out of range for slot %x", slot) {
		t.Fatalf("257-bit value: %v", err)
	}

	r = cloneResult(good)
	r.StorageProof[0].Proof = r.StorageProof[0].Proof[:1]
	// Upstream proofs list nodes from the root down: the second one is missing.
	_, err := VerifyAccount(root, addr, r)
	want := fmt.Sprintf("storage proof %x: proof node 1 (hash %x) missing", slot, crypto.Keccak256Hash(good.StorageProof[0].Proof[1]))
	if err == nil || err.Error() != want {
		t.Fatalf("truncated storage proof: %v, want %s", err, want)
	}
}

func TestAbsentAccountFieldsChecked(t *testing.T) {
	f := loadFixture(t)
	e := f.Entries[3] // absent account
	for name, tamper := range map[string]func(r *AccountResult){
		"nonce":       func(r *AccountResult) { r.Nonce = 1 },
		"codeHash":    func(r *AccountResult) { r.CodeHash = common.Hash{1} },
		"storageHash": func(r *AccountResult) { r.StorageHash = common.Hash{1} },
	} {
		r := cloneResult(e.Result)
		tamper(r)
		_, err := VerifyAccount(f.Header.Root, e.Address, r)
		if !errors.Is(err, ErrAccountMismatch) || err.Error() != "claimed account fields do not match proven account: account absent but non-empty fields claimed" {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// Zero and empty hashes both describe an absent account.
	r := cloneResult(e.Result)
	r.CodeHash, r.StorageHash, r.Balance = types.EmptyCodeHash, types.EmptyRootHash, nil
	if v, err := VerifyAccount(f.Header.Root, e.Address, r); err != nil || v.Account != nil {
		t.Fatalf("empty claims: %v, %v", v, err)
	}
	// A slot of an absent account must be zero.
	r.StorageProof = []StorageResult{{Key: "0x1", Value: (*hexutil.Big)(big.NewInt(5))}}
	_, err := VerifyAccount(f.Header.Root, e.Address, r)
	if want := fmt.Sprintf("%v: slot %x non-zero in empty storage", ErrStorageMismatch, common.BigToHash(common.Big1)); err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %s", err, want)
	}
	r.StorageProof[0].Value = nil
	if v, err := VerifyAccount(f.Header.Root, e.Address, r); err != nil || v.Storage[common.BigToHash(common.Big1)] != (common.Hash{}) {
		t.Fatalf("zero slot: %v, %v", v, err)
	}
}

func TestUndecodableAccountLeaf(t *testing.T) {
	tr := trie.NewEmpty(triedb.NewDatabase(rawdb.NewMemoryDatabase(), nil))
	a := common.HexToAddress("0x1234")
	tr.MustUpdate(crypto.Keccak256(a.Bytes()), []byte{0x01, 0x02, 0x03})
	db := memorydb.New()
	if err := tr.Prove(crypto.Keccak256(a.Bytes()), db); err != nil {
		t.Fatal(err)
	}
	var nodes []hexutil.Bytes
	it := db.NewIterator(nil, nil)
	for it.Next() {
		nodes = append(nodes, common.CopyBytes(it.Value()))
	}
	it.Release()
	_, err := VerifyAccount(tr.Hash(), a, &AccountResult{Address: a, AccountProof: nodes})
	if err == nil || err.Error() != "decode account: rlp: expected input list for types.StateAccount" {
		t.Fatalf("err = %v", err)
	}
	if ok, err := newRecordingDB(nodes).Has(crypto.Keccak256(nodes[0])); !ok || err != nil {
		t.Fatalf("Has = %v, %v", ok, err)
	}
}

func TestVerifyCode(t *testing.T) {
	code := []byte{0x60, 0x00}
	if err := VerifyCode(crypto.Keccak256Hash(code), code); err != nil {
		t.Fatal(err)
	}
	err := VerifyCode(types.EmptyCodeHash, code)
	if want := fmt.Sprintf("code hash mismatch: have %x want %x", crypto.Keccak256Hash(code), types.EmptyCodeHash); err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %s", err, want)
	}
}

func TestParseStorageKeyErrors(t *testing.T) {
	long := "1" + fmt.Sprintf("%064d", 0)
	if _, err := ParseStorageKey("0x" + long); err == nil || err.Error() != fmt.Sprintf("storage key too long: %q", long) {
		t.Fatalf("err = %v", err)
	}
	if _, err := ParseStorageKey("0Xgg"); err == nil || err.Error() != `invalid storage key "gg": invalid hex string` {
		t.Fatalf("err = %v", err)
	}
	if got, err := ParseStorageKey(""); err != nil || got != (common.Hash{}) {
		t.Fatalf("empty key = %x, %v", got, err)
	}
}
