package rpcapi

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/pulsechainlite/pulselite/internal/testutil"
)

// errorString is the ABI encoding of Error(reason), as solidity reverts.
func errorString(reason string) []byte {
	out := []byte{0x08, 0xc3, 0x79, 0xa0}
	out = append(out, common.LeftPadBytes([]byte{0x20}, 32)...)
	out = append(out, common.LeftPadBytes(big.NewInt(int64(len(reason))).Bytes(), 32)...)
	return append(out, common.RightPadBytes([]byte(reason), 32)...)
}

// revertInit is init code that reverts with data.
func revertInit(data []byte) []byte {
	var code []byte
	for off := 0; off < len(data); off += 32 {
		word := make([]byte, 32)
		copy(word, data[off:])
		code = append(code, 0x7f) // PUSH32 word
		code = append(code, word...)
		code = append(code, 0x60, byte(off), 0x52) // PUSH1 off MSTORE
	}
	return append(code, 0x60, byte(len(data)), 0x60, 0x00, 0xfd) // PUSH1 len PUSH1 0 REVERT
}

func signedTx(t *testing.T, tc *testutil.Chain, nonce uint64, value *big.Int) hexutil.Bytes {
	t.Helper()
	return signTx(t, tc.Key, tc.Config.ChainID, nonce, value)
}

func signTx(t *testing.T, key *ecdsa.PrivateKey, chainID *big.Int, nonce uint64, value *big.Int) hexutil.Bytes {
	t.Helper()
	to := common.HexToAddress("0x1234")
	tx, err := types.SignNewTx(key, types.LatestSignerForChainID(chainID), &types.DynamicFeeTx{
		ChainID: chainID, Nonce: nonce, GasTipCap: big.NewInt(params.GWei), GasFeeCap: big.NewInt(100 * params.GWei),
		Gas: 21000, To: &to, Value: value,
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestCallRevertReason(t *testing.T) {
	e := newEnv(t, envOpts{})
	data := errorString("boom")
	call := map[string]any{"from": e.tc.Sender, "data": hexutil.Bytes(revertInit(data))}
	var ret hexutil.Bytes
	err := e.call(t, &ret, "eth_call", call, "latest")
	wantErr(t, err, "execution reverted: boom")
	var de rpc.DataError
	if !errors.As(err, &de) || de.ErrorData() != hexutil.Encode(data) {
		t.Fatalf("error data = %v, want %s", de, hexutil.Encode(data))
	}
	var ec rpc.Error
	if !errors.As(err, &ec) || ec.ErrorCode() != 3 {
		t.Fatalf("error code = %v, want 3", ec)
	}

	var gas hexutil.Uint64
	err = e.call(t, &gas, "eth_estimateGas", call)
	wantErr(t, err, "execution reverted: boom")
	if !errors.As(err, &de) || de.ErrorData() != hexutil.Encode(data) {
		t.Fatalf("estimate error data = %v", de)
	}

	// Revert data that is not an Error(string) keeps the plain message.
	odd := []byte{0xde, 0xad}
	err = e.call(t, &ret, "eth_call", map[string]any{"data": hexutil.Bytes(revertInit(odd))}, "latest")
	wantErr(t, err, "execution reverted")
	if !errors.As(err, &de) || de.ErrorData() != "0xdead" {
		t.Fatalf("error data = %v, want 0xdead", de)
	}

	// A revert without data is a plain execution error.
	err = e.call(t, &ret, "eth_call", map[string]any{"data": hexutil.Bytes{0x60, 0x00, 0x60, 0x00, 0xfd}}, "latest")
	wantErr(t, err, "execution reverted")
	if errors.As(err, &de) && de.ErrorData() != nil {
		t.Fatalf("revert without data carries error data %v", de.ErrorData())
	}
}

func TestCallRejectsOverrides(t *testing.T) {
	e := newEnv(t, envOpts{})
	call := map[string]any{"to": e.tc.Store}
	var ret hexutil.Bytes
	override := map[string]any{e.tc.Sender.Hex(): map[string]any{"balance": "0x1"}}
	wantErr(t, e.call(t, &ret, "eth_call", call, "latest", override), "state/block overrides are not supported by the lite node")
	wantErr(t, e.call(t, &ret, "eth_call", call, "latest", nil, map[string]any{"number": "0x1"}),
		"state/block overrides are not supported by the lite node")
	var gas hexutil.Uint64
	wantErr(t, e.call(t, &gas, "eth_estimateGas", call, "latest", override), "state/block overrides are not supported by the lite node")
	// Empty overrides are accepted.
	e.mustCall(t, &ret, "eth_call", call, "latest", map[string]any{}, nil)
	e.mustCall(t, &gas, "eth_estimateGas", call, nil, map[string]any{})

	wantErr(t, e.call(t, &ret, "eth_call", call, "0x64"), fmt.Sprintf("block #100: %v", ErrNotInWindow))
	wantErr(t, e.call(t, &gas, "eth_estimateGas", call, "0x64"), fmt.Sprintf("block #100: %v", ErrNotInWindow))
	both := map[string]any{"to": e.tc.Store, "gasPrice": "0x1", "maxFeePerGas": "0x2"}
	wantErr(t, e.call(t, &ret, "eth_call", both, "latest"), "both gasPrice and (maxFeePerGas or maxPriorityFeePerGas) specified")
	wantErr(t, e.call(t, &gas, "eth_estimateGas", both), "both gasPrice and (maxFeePerGas or maxPriorityFeePerGas) specified")
}

func TestEstimateGasFailure(t *testing.T) {
	e := newEnv(t, envOpts{})
	poor := common.HexToAddress("0x9999")
	call := map[string]any{"from": poor, "to": e.tc.Store, "value": "0x1"}
	var gas hexutil.Uint64
	err := e.call(t, &gas, "eth_estimateGas", call)
	wantErr(t, err, "failed with 30000000 gas: insufficient funds for gas * price + value: address 0x0000000000000000000000000000000000009999 have 0 want 1")
}

func TestToMessage(t *testing.T) {
	from, to := common.HexToAddress("0x1"), common.HexToAddress("0x2")
	u64 := func(v uint64) *hexutil.Uint64 { x := hexutil.Uint64(v); return &x }
	bg := func(v int64) *hexutil.Big { return (*hexutil.Big)(big.NewInt(v)) }
	input, data := hexutil.Bytes{1}, hexutil.Bytes{2}
	al := types.AccessList{{Address: to}}
	baseFee := big.NewInt(100)
	cases := []struct {
		name                  string
		args                  TransactionArgs
		baseFee               *big.Int
		gas                   uint64
		price, feeCap, tipCap int64
		data                  []byte
	}{
		{"defaults", TransactionArgs{}, baseFee, 1000, 0, 0, 0, nil},
		{"gas over the cap", TransactionArgs{Gas: u64(5000)}, baseFee, 2000, 0, 0, 0, nil},
		{"legacy price", TransactionArgs{GasPrice: bg(150), Data: &data}, baseFee, 1000, 150, 150, 150, data},
		{"no base fee", TransactionArgs{GasPrice: bg(7)}, nil, 1000, 7, 7, 7, nil},
		{"no base fee, no price", TransactionArgs{}, nil, 1000, 0, 0, 0, nil},
		{"tip under the cap", TransactionArgs{MaxFeePerGas: bg(500), MaxPriorityFeePerGas: bg(20)}, baseFee, 1000, 120, 500, 20, nil},
		{"tip over the cap", TransactionArgs{MaxFeePerGas: bg(110), MaxPriorityFeePerGas: bg(20)}, baseFee, 1000, 110, 110, 20, nil},
		{"input wins over data", TransactionArgs{Input: &input, Data: &data}, baseFee, 1000, 0, 0, 0, input},
	}
	for _, c := range cases {
		args := c.args
		args.From, args.To, args.Value, args.AccessList = &from, &to, bg(9), &al
		gasCap := uint64(2000)
		def := uint64(1000)
		msg, err := args.toMessage(c.baseFee, gasCap, def)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if msg.From != from || *msg.To != to || msg.Value.Int64() != 9 || len(msg.AccessList) != 1 ||
			!msg.SkipNonceChecks || !msg.SkipFromEOACheck {
			t.Fatalf("%s: message = %+v", c.name, msg)
		}
		if msg.GasLimit != c.gas || msg.GasPrice.Int64() != c.price || msg.GasFeeCap.Int64() != c.feeCap ||
			msg.GasTipCap.Int64() != c.tipCap || string(msg.Data) != string(c.data) {
			t.Errorf("%s: gas %d price %s feeCap %s tipCap %s data %x, want %d %d %d %d %x", c.name,
				msg.GasLimit, msg.GasPrice, msg.GasFeeCap, msg.GasTipCap, msg.Data, c.gas, c.price, c.feeCap, c.tipCap, c.data)
		}
	}
	// Without a cap the requested gas is used.
	msg, err := (&TransactionArgs{Gas: u64(5000)}).toMessage(baseFee, 0, 0)
	if err != nil || msg.GasLimit != 5000 || msg.From != (common.Address{}) || msg.Value.Sign() != 0 {
		t.Fatalf("uncapped message = %+v, %v", msg, err)
	}
	_, err = (&TransactionArgs{GasPrice: bg(1), MaxPriorityFeePerGas: bg(1)}).toMessage(baseFee, 0, 0)
	wantErr(t, err, "both gasPrice and (maxFeePerGas or maxPriorityFeePerGas) specified")
}

func TestNoOverrides(t *testing.T) {
	raw := func(s string) *json.RawMessage { r := json.RawMessage(s); return &r }
	for _, ok := range []*json.RawMessage{nil, raw(""), raw("null"), raw("{}")} {
		if err := noOverrides(ok); err != nil {
			t.Errorf("noOverrides(%v) = %v", ok, err)
		}
	}
	wantErr(t, noOverrides(raw(`{"0x1":{}}`)), "state/block overrides are not supported by the lite node")
}

func TestSendRawTransaction(t *testing.T) {
	e := newEnv(t, envOpts{})
	var next hexutil.Uint64
	e.mustCall(t, &next, "eth_getTransactionCount", e.tc.Sender, "latest")
	var hash common.Hash

	wantErr(t, e.call(t, &hash, "eth_sendRawTransaction", signedTx(t, e.tc, uint64(next), big.NewInt(1))),
		"transaction propagation not available")

	var sent []*types.Transaction
	e.b.SendTx = func(_ context.Context, tx *types.Transaction) error {
		sent = append(sent, tx)
		return nil
	}
	raw := signedTx(t, e.tc, uint64(next), big.NewInt(1))
	e.mustCall(t, &hash, "eth_sendRawTransaction", raw)
	var want types.Transaction
	if err := want.UnmarshalBinary(raw); err != nil {
		t.Fatal(err)
	}
	if hash != want.Hash() || len(sent) != 1 || sent[0].Hash() != want.Hash() {
		t.Fatalf("hash %x, sent %d", hash, len(sent))
	}

	wantErr(t, e.call(t, &hash, "eth_sendRawTransaction", signedTx(t, e.tc, 0, big.NewInt(1))),
		fmt.Sprintf("nonce too low: next nonce %d, tx nonce 0", next))
	huge := new(big.Int).Mul(big.NewInt(1e18), big.NewInt(1e18))
	bal := e.tc.Balance(e.tc.Blocks[5].Root(), e.tc.Sender).ToBig()
	cost := new(big.Int).Add(huge, big.NewInt(21000*100*params.GWei))
	wantErr(t, e.call(t, &hash, "eth_sendRawTransaction", signedTx(t, e.tc, uint64(next), huge)),
		fmt.Sprintf("insufficient funds for gas * price + value: balance %s, tx cost %s", bal, cost))
	other, _ := crypto.GenerateKey()
	wantErr(t, e.call(t, &hash, "eth_sendRawTransaction", signTx(t, other, big.NewInt(1), 0, big.NewInt(1))),
		fmt.Sprintf("invalid chain id 1 (want %d)", e.tc.Config.ChainID))
	wantErr(t, e.call(t, &hash, "eth_sendRawTransaction", hexutil.Bytes{0x01}), "typed transaction too short")

	e.b.SendTx = func(context.Context, *types.Transaction) error { return errors.New("no peers") }
	wantErr(t, e.call(t, &hash, "eth_sendRawTransaction", raw), "no peers")
	if len(sent) != 1 {
		t.Fatalf("rejected transactions were sent: %d", len(sent))
	}
}
