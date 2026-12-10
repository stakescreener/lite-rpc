package proof

import (
	"bytes"
	"math/big"
	"sync"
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

// smallWorld is a state with 40 accounts; rich has code and 30 storage slots.
type smallWorld struct {
	root     common.Hash
	accounts map[common.Address]*types.StateAccount
	storage  map[common.Hash]common.Hash // rich's slots
	rich     common.Address
	slots    []common.Hash // rich's slots, then two absent ones
	results  []*AccountResult
	foreign  []hexutil.Bytes // nodes from other proofs
}

var (
	worldOnce sync.Once
	world     *smallWorld
)

func proveKey(tr *trie.Trie, key []byte) []hexutil.Bytes {
	db := memorydb.New()
	if err := tr.Prove(key, db); err != nil {
		panic(err)
	}
	var out []hexutil.Bytes
	it := db.NewIterator(nil, nil)
	for it.Next() {
		out = append(out, common.CopyBytes(it.Value()))
	}
	it.Release()
	return out
}

func buildWorld() *smallWorld {
	w := &smallWorld{accounts: map[common.Address]*types.StateAccount{}, storage: map[common.Hash]common.Hash{}, rich: common.HexToAddress("0x00000000000000000000000000000000000000aa")}
	st := trie.NewEmpty(triedb.NewDatabase(rawdb.NewMemoryDatabase(), nil))
	for i := 1; i <= 30; i++ {
		slot, val := common.BigToHash(big.NewInt(int64(i*i))), common.BigToHash(big.NewInt(int64(i*1000+7)))
		enc, _ := rlp.EncodeToBytes(common.TrimLeftZeroes(val.Bytes()))
		st.MustUpdate(crypto.Keccak256(slot.Bytes()), enc)
		w.storage[slot] = val
		w.slots = append(w.slots, slot)
	}
	w.slots = append(w.slots, common.BigToHash(big.NewInt(2)), common.BigToHash(big.NewInt(1<<40)))
	tr := trie.NewEmpty(triedb.NewDatabase(rawdb.NewMemoryDatabase(), nil))
	for i := 0; i < 40; i++ {
		a := common.BigToAddress(big.NewInt(int64(i*7919 + 1)))
		acc := &types.StateAccount{Nonce: uint64(i), Balance: uint256.NewInt(uint64(i) * 1e9), Root: types.EmptyRootHash, CodeHash: types.EmptyCodeHash.Bytes()}
		if i == 0 {
			a = w.rich
			acc.Root, acc.CodeHash, acc.Balance = st.Hash(), crypto.Keccak256([]byte{0x60, 0x00}), uint256.NewInt(5e18)
		}
		enc, _ := rlp.EncodeToBytes(acc)
		tr.MustUpdate(crypto.Keccak256(a.Bytes()), enc)
		w.accounts[a] = acc
	}
	w.root = tr.Hash()
	result := func(a common.Address, slots []common.Hash) *AccountResult {
		res := &AccountResult{Address: a, AccountProof: proveKey(tr, crypto.Keccak256(a.Bytes())), Balance: (*hexutil.Big)(new(big.Int))}
		if acc := w.accounts[a]; acc != nil {
			res.Balance, res.Nonce = (*hexutil.Big)(acc.Balance.ToBig()), hexutil.Uint64(acc.Nonce)
			res.CodeHash, res.StorageHash = common.BytesToHash(acc.CodeHash), acc.Root
		}
		for _, s := range slots {
			res.StorageProof = append(res.StorageProof, StorageResult{Key: s.Hex(), Value: (*hexutil.Big)(w.storage[s].Big()), Proof: proveKey(st, crypto.Keccak256(s.Bytes()))})
		}
		return res
	}
	w.results = []*AccountResult{
		result(w.rich, []common.Hash{w.slots[0], w.slots[17], w.slots[30], w.slots[31]}),
		result(common.BigToAddress(big.NewInt(7919*5+1)), nil),
		result(common.HexToAddress("0xffffffffffffffffffffffffffffffffffffffff"), nil),
	}
	for _, s := range w.slots[1:8] {
		w.foreign = append(w.foreign, proveKey(st, crypto.Keccak256(s.Bytes()))...)
	}
	for a := range w.accounts {
		w.foreign = append(w.foreign, proveKey(tr, crypto.Keccak256(a.Bytes()))...)
		if len(w.foreign) > 200 {
			break
		}
	}
	return w
}

// mutate changes res as ops say, four bytes per change.
func (w *smallWorld) mutate(res *AccountResult, ops []byte) {
	for len(ops) >= 4 {
		op, a, b, c := ops[0], int(ops[1]), int(ops[2]), int(ops[3])
		ops = ops[4:]
		lists := []*[]hexutil.Bytes{&res.AccountProof}
		for i := range res.StorageProof {
			lists = append(lists, &res.StorageProof[i].Proof)
		}
		list := lists[a%len(lists)]
		n := len(*list)
		switch op % 14 {
		case 0: // flip a byte
			if n > 0 && len((*list)[b%n]) > 0 {
				node := common.CopyBytes((*list)[b%n])
				node[c%len(node)] ^= byte(1 + a>>4)
				(*list)[b%n] = node
			}
		case 1: // drop a node
			if n > 0 {
				*list = append((*list)[:b%n:b%n], (*list)[b%n+1:]...)
			}
		case 2: // duplicate a node
			if n > 0 {
				*list = append(*list, (*list)[b%n])
			}
		case 3: // swap two nodes
			if n > 0 {
				(*list)[b%n], (*list)[c%n] = (*list)[c%n], (*list)[b%n]
			}
		case 4: // truncate a node
			if n > 0 && len((*list)[b%n]) > 0 {
				(*list)[b%n] = (*list)[b%n][:c%len((*list)[b%n])]
			}
		case 5: // add a foreign node
			*list = append(*list, w.foreign[(b<<8|c)%len(w.foreign)])
		case 6: // claim another balance
			res.Balance = (*hexutil.Big)(new(big.Int).Add((*big.Int)(res.Balance), big.NewInt(int64(b-128))))
		case 7: // claim another nonce
			res.Nonce ^= hexutil.Uint64(b + 1)
		case 8: // claim another code hash
			res.CodeHash[b%32] ^= byte(c + 1)
		case 9: // claim another storage root
			res.StorageHash[b%32] ^= byte(c + 1)
		case 10: // claim another storage value
			if len(res.StorageProof) > 0 {
				sp := &res.StorageProof[b%len(res.StorageProof)]
				v := new(big.Int)
				if sp.Value != nil {
					v.Set((*big.Int)(sp.Value))
				}
				switch c % 3 {
				case 0:
					sp.Value = (*hexutil.Big)(v.Add(v, big.NewInt(int64(c+1))))
				case 1:
					sp.Value = nil
				case 2:
					sp.Value = (*hexutil.Big)(v.Neg(v.Add(v, common.Big1)))
				}
			}
		case 11: // ask for another slot with the same proof
			if len(res.StorageProof) > 0 {
				s := w.slots[c%len(w.slots)]
				keys := []string{s.Hex(), hexutil.EncodeBig(s.Big()), "0x" + common.Bytes2Hex(s.Bytes())[1:], "0X" + common.Bytes2Hex(s.Bytes())}
				res.StorageProof[b%len(res.StorageProof)].Key = keys[a%len(keys)]
			}
		case 12: // move a storage proof to another key
			if k := len(res.StorageProof); k > 1 {
				res.StorageProof[b%k].Proof, res.StorageProof[c%k].Proof = res.StorageProof[c%k].Proof, res.StorageProof[b%k].Proof
			}
		case 13: // claim another address
			res.Address[b%20] ^= byte(c + 1)
		}
	}
}

// FuzzVerifyAccount: a proof from the trie, however it is changed, is either
// rejected or proves the true account and the true value of every slot.
func FuzzVerifyAccount(f *testing.F) {
	worldOnce.Do(func() { world = buildWorld() })
	f.Add(uint8(0), []byte{})
	f.Add(uint8(1), []byte{})
	f.Add(uint8(2), []byte{})
	for op := byte(0); op < 14; op++ {
		f.Add(uint8(0), []byte{op, 1, 2, 3})
		f.Add(uint8(0), []byte{op, 0, 0, 0, op, 3, 5, 7})
	}
	f.Add(uint8(2), []byte{6, 0, 129, 0}) // claim a balance for an absent account
	f.Add(uint8(0), []byte{11, 0, 0, 30, 10, 0, 0, 1})
	f.Fuzz(func(t *testing.T, which uint8, ops []byte) {
		w := world
		want := w.results[int(which)%len(w.results)]
		res := cloneResult(want)
		w.mutate(res, ops)
		v, err := VerifyAccount(w.root, want.Address, res)
		if err != nil {
			return
		}
		truth := w.accounts[want.Address]
		switch {
		case truth == nil && (v.Account != nil || !claimedEmpty(res)):
			t.Fatalf("absent account accepted as %+v (claimed balance %v nonce %d)", v.Account, res.Balance, res.Nonce)
		case truth != nil && (v.Account == nil || v.Account.Nonce != truth.Nonce || !v.Account.Balance.Eq(truth.Balance) ||
			v.Account.Root != truth.Root || !bytes.Equal(v.Account.CodeHash, truth.CodeHash)):
			t.Fatalf("account accepted as %+v, true %+v", v.Account, truth)
		case truth != nil && (uint64(res.Nonce) != truth.Nonce || (*big.Int)(res.Balance).Cmp(truth.Balance.ToBig()) != 0 ||
			res.StorageHash != truth.Root || res.CodeHash != common.BytesToHash(truth.CodeHash)):
			t.Fatalf("claimed balance %v nonce %d code %x storage %x accepted, true %+v", res.Balance, res.Nonce, res.CodeHash, res.StorageHash, truth)
		}
		for _, sp := range res.StorageProof {
			slot, err := ParseStorageKey(sp.Key)
			if err != nil {
				t.Fatalf("key %q accepted: %v", sp.Key, err)
			}
			var trueVal common.Hash
			if want.Address == w.rich {
				trueVal = w.storage[slot]
			}
			claimed := common.Hash{}
			if sp.Value != nil {
				claimed = common.BigToHash((*big.Int)(sp.Value))
			}
			if v.Storage[slot] != trueVal || claimed != trueVal || (sp.Value != nil && (*big.Int)(sp.Value).Sign() < 0) {
				t.Fatalf("slot %x accepted as %x (claimed %v), true %x", slot, v.Storage[slot], sp.Value, trueVal)
			}
		}
	})
}
