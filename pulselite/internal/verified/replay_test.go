package verified_test

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/pulsechainlite/pulselite/internal/proof"
	"github.com/pulsechainlite/pulselite/internal/testutil"
	"github.com/pulsechainlite/pulselite/internal/upstream"
	"github.com/pulsechainlite/pulselite/internal/verified"
)

// Replies saved from rpc.pulsechain.com (369) and rpc.v4.testnet.pulsechain.com
// (943), both Erigon 2.4.1: WPLS proofs and code at a head block, the proof
// of an externally owned account, and error replies.
var savedProofs = []struct {
	chain   string
	block   verified.BlockRef
	wpls    common.Address
	balance string
}{
	{"369", verified.BlockRef{Number: 28237016, Hash: common.HexToHash("0x5e00071ff3dd0d0cd1047e1bf0146e625d33795f75e5f811ad99151bd0bbb751")},
		common.HexToAddress("0xA1077a294dDE1B09bB078844df40758a5D0f9a27"), "0x62163a28ffe6789d19f3c0099a"},
	{"943", verified.BlockRef{Number: 26080773, Hash: common.HexToHash("0x6b4751e3ac6294ac35e2f620e4db1484a8985ebbb6dee841f0d4725e98b6b296")},
		common.HexToAddress("0x70499adEBB11Efd915E3b69E700c331778628707"), "0x5225ae8d1bf16ad48db6c21735"},
}

var eoa = common.HexToAddress("0x00000000000000000000000000000000deadbeef")

func savedPool(t *testing.T, chain string, wpls common.Address, blockHash common.Hash) *upstream.Pool {
	t.Helper()
	srv := testutil.ReplayServer(t, "testdata", func(method string, params []json.RawMessage) string {
		param := func(i int) string {
			if i < len(params) {
				return strings.ToLower(string(params[i]))
			}
			return ""
		}
		switch method {
		case "eth_getProof":
			switch {
			case strings.Contains(param(2), `"0x100000"`):
				return "proof_old_" + chain + ".json"
			case param(0) == strings.ToLower(`"`+eoa.Hex()+`"`):
				return "proof_eoa_" + chain + ".json"
			case param(0) == strings.ToLower(`"`+wpls.Hex()+`"`):
				return "proof_" + chain + ".json"
			}
		case "eth_getCode":
			return "code_" + chain + ".json"
		case "eth_getBlockByHash":
			if param(0) == strings.ToLower(`"`+blockHash.Hex()+`"`) {
				return "proof_header_" + chain + ".json"
			}
			return "null_block_" + chain + ".json"
		case "eth_getBlockByNumber":
			return "error_params_" + chain + ".json"
		case "eth_noSuchMethod":
			return "error_method_" + chain + ".json"
		}
		return ""
	})
	pool, err := upstream.NewPool([]string{srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return pool
}

func TestSavedProofReplies(t *testing.T) {
	ctx := context.Background()
	slots := []common.Hash{common.BigToHash(big.NewInt(0)), common.BigToHash(big.NewInt(1)), common.BigToHash(big.NewInt(2))}
	for _, c := range savedProofs {
		pool := savedPool(t, c.chain, c.wpls, c.block.Hash)
		be := &verified.RPCBackend{Pool: pool}
		hs, err := be.HeadersByHash(ctx, []common.Hash{c.block.Hash})
		if err != nil || hs[0].Hash() != c.block.Hash || hs[0].Number.Uint64() != c.block.Number {
			t.Fatalf("%s header: %v, %v", c.chain, hs, err)
		}
		root := hs[0].Root
		reqs := []verified.ProofRequest{{Address: c.wpls, Slots: slots}, {Address: eoa}}
		var vs []*proof.Verified
		res, err := be.CheckedProofs(ctx, c.block, reqs, func(i int, res *proof.AccountResult) error {
			v, err := proof.VerifyAccount(root, reqs[i].Address, res)
			if err == nil {
				vs = append(vs, v)
			}
			return err
		})
		if err != nil || len(res) != 2 || len(vs) != 2 {
			t.Fatalf("%s proofs: %v", c.chain, err)
		}
		w := res[0]
		// WPLS: name "Wrapped Pulse", symbol "WPLS", 18 decimals.
		if w.Balance.String() != c.balance || w.Nonce != 1 ||
			w.StorageProof[0].Value.String() != "0x577261707065642050756c73650000000000000000000000000000000000001a" ||
			w.StorageProof[1].Value.String() != "0x57504c5300000000000000000000000000000000000000000000000000000008" ||
			w.StorageProof[2].Value.String() != "0x12" {
			t.Fatalf("%s WPLS proof values: %+v", c.chain, w)
		}
		if a := res[1]; a.Balance.String() != "0x5152a6" || a.Nonce != 0 || a.CodeHash != crypto.Keccak256Hash(nil) {
			t.Fatalf("%s EOA proof values: %+v", c.chain, a)
		}
		codes, err := be.Codes(ctx, c.block, []verified.CodeRequest{{Address: c.wpls, Hash: w.CodeHash}})
		if err != nil || len(codes[0]) != 2058 {
			t.Fatalf("%s code: %d bytes, %v; want 2058", c.chain, len(codes[0]), err)
		}
		// The real proof does not verify against any other root.
		if _, err := proof.VerifyAccount(common.Hash{1}, c.wpls, res[0]); err == nil {
			t.Fatalf("%s proof verified against a wrong root", c.chain)
		}

		// Error replies keep their JSON-RPC code and message.
		for _, e := range []struct {
			method string
			args   []any
			code   int
			msg    string
		}{
			{"eth_getProof", []any{c.wpls, []string{}, "0x100000"}, -32000, "requested block is too old"},
			{"eth_noSuchMethod", nil, -32601, "does not exist/is not available"},
			{"eth_getBlockByNumber", []any{"notanumber", false}, -32602, "hex string without 0x prefix"},
		} {
			var out json.RawMessage
			err := pool.Call(ctx, &out, false, e.method, e.args...)
			var re rpc.Error
			if !errors.As(err, &re) || re.ErrorCode() != e.code || !strings.Contains(err.Error(), e.msg) {
				t.Fatalf("%s %s: %v, want code %d %q", c.chain, e.method, err, e.code, e.msg)
			}
		}
		if _, err := be.HeadersByHash(ctx, []common.Hash{{1}}); err == nil || !strings.Contains(err.Error(), "not found upstream") {
			t.Fatalf("%s null header: %v, want not found", c.chain, err)
		}
	}
}
