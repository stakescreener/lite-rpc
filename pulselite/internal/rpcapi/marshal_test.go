package rpcapi

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/pulsechainlite/pulselite/internal/testutil"
)

func TestMarshalHeaderOptionalFields(t *testing.T) {
	blobGas, excess := uint64(131072), uint64(5)
	beacon, requests := common.Hash{1}, common.Hash{2}
	h := &types.Header{Number: big.NewInt(1), Difficulty: new(big.Int), BlobGasUsed: &blobGas, ExcessBlobGas: &excess,
		ParentBeaconRoot: &beacon, RequestsHash: &requests}
	out := marshalHeader(h)
	if out["blobGasUsed"] != hexutil.Uint64(blobGas) || out["excessBlobGas"] != hexutil.Uint64(excess) ||
		out["parentBeaconBlockRoot"] != &beacon || out["requestsHash"] != &requests {
		t.Fatalf("header = %v", out)
	}
	for _, k := range []string{"baseFeePerGas", "withdrawalsRoot"} {
		if _, ok := out[k]; ok {
			t.Fatalf("%s set for a header without it", k)
		}
	}
	plain := marshalHeader(&types.Header{Number: big.NewInt(1), Difficulty: new(big.Int)})
	for _, k := range []string{"blobGasUsed", "excessBlobGas", "parentBeaconBlockRoot", "requestsHash"} {
		if _, ok := plain[k]; ok {
			t.Fatalf("%s set for a header without it", k)
		}
	}
}

func TestMarshalTransactionTypes(t *testing.T) {
	cfg := testutil.Config()
	key, _ := crypto.GenerateKey()
	from := crypto.PubkeyToAddress(key.PublicKey)
	to := common.HexToAddress("0x1234")
	signer := types.LatestSignerForChainID(cfg.ChainID)
	sign := func(inner types.TxData) *types.Transaction {
		tx, err := types.SignNewTx(key, signer, inner)
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	block := common.Hash{9}
	baseFee := big.NewInt(100)

	legacy := sign(&types.LegacyTx{Nonce: 1, GasPrice: big.NewInt(500), Gas: 21000, To: &to})
	r := newRPCTransaction(legacy, block, 3, 0, 2, baseFee, cfg)
	if r.From != from || r.ChainID.ToInt().Cmp(cfg.ChainID) != 0 || r.YParity != nil || r.Accesses != nil ||
		r.GasPrice.ToInt().Int64() != 500 || uint64(*r.TransactionIndex) != 2 || r.BlockNumber.ToInt().Int64() != 3 {
		t.Fatalf("legacy = %+v", r)
	}
	unprotected, err := types.SignTx(types.NewTx(&types.LegacyTx{GasPrice: big.NewInt(1), Gas: 21000}), types.HomesteadSigner{}, key)
	if err != nil {
		t.Fatal(err)
	}
	if r := newRPCTransaction(unprotected, block, 3, 0, 0, baseFee, cfg); r.ChainID != nil || r.From != from {
		t.Fatalf("unprotected legacy = %+v", r)
	}

	al := types.AccessList{{Address: to, StorageKeys: []common.Hash{{1}}}}
	accessList := sign(&types.AccessListTx{ChainID: cfg.ChainID, GasPrice: big.NewInt(300), Gas: 30000, To: &to, AccessList: al})
	r = newRPCTransaction(accessList, block, 3, 0, 0, baseFee, cfg)
	if r.Accesses == nil || len(*r.Accesses) != 1 || r.YParity == nil || r.GasFeeCap != nil || r.GasPrice.ToInt().Int64() != 300 {
		t.Fatalf("access list = %+v", r)
	}

	dynamic := sign(&types.DynamicFeeTx{ChainID: cfg.ChainID, GasTipCap: big.NewInt(20), GasFeeCap: big.NewInt(110), Gas: 21000, To: &to})
	if r := newRPCTransaction(dynamic, block, 3, 0, 0, baseFee, cfg); r.GasPrice.ToInt().Int64() != 110 || r.GasTipCap.ToInt().Int64() != 20 {
		t.Fatalf("dynamic fee capped = %+v", r)
	}
	if r := newRPCTransaction(dynamic, block, 3, 0, 0, big.NewInt(50), cfg); r.GasPrice.ToInt().Int64() != 70 {
		t.Fatalf("dynamic fee effective price = %s, want 70", r.GasPrice.ToInt())
	}
	// Without a block the price is the fee cap and no position is set.
	if r := newRPCTransaction(dynamic, common.Hash{}, 0, 0, 0, baseFee, cfg); r.GasPrice.ToInt().Int64() != 110 ||
		r.BlockHash != nil || r.BlockNumber != nil || r.TransactionIndex != nil {
		t.Fatalf("pending dynamic fee = %+v", r)
	}

	hashes := []common.Hash{{0x01, 0x02}}
	blob := sign(&types.BlobTx{ChainID: uint256.MustFromBig(cfg.ChainID), GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(200),
		Gas: 21000, To: to, BlobFeeCap: uint256.NewInt(1), BlobHashes: hashes})
	if r := newRPCTransaction(blob, block, 3, 0, 0, baseFee, cfg); len(r.BlobVersionedHashes) != 1 || r.BlobVersionedHashes[0] != hashes[0] {
		t.Fatalf("blob = %+v", r)
	}
}

func TestMarshalReceiptFields(t *testing.T) {
	key, _ := crypto.GenerateKey()
	cfg := testutil.Config()
	signer := types.LatestSignerForChainID(cfg.ChainID)
	tx, err := types.SignNewTx(key, signer, &types.LegacyTx{GasPrice: big.NewInt(1), Gas: 60000})
	if err != nil {
		t.Fatal(err)
	}
	created := common.HexToAddress("0xc0ffee")
	r := &types.Receipt{PostState: []byte{0xaa}, BlockNumber: big.NewInt(3), ContractAddress: created, EffectiveGasPrice: big.NewInt(1)}
	out := marshalReceipt(r, tx, signer)
	if _, ok := out["status"]; ok {
		t.Fatal("pre-Byzantium receipt has a status")
	}
	if string(out["root"].(hexutil.Bytes)) != "\xaa" || out["contractAddress"] != created || out["to"] != (*common.Address)(nil) ||
		out["from"] != crypto.PubkeyToAddress(key.PublicKey) || len(out["logs"].([]*types.Log)) != 0 {
		t.Fatalf("receipt = %v", out)
	}
}
