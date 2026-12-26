package rpcapi

import (
	"errors"
	"math/big"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/pulsechainlite/pulselite/internal/testutil"
)

type obj = map[string]any

func word(v int64) common.Hash { return common.BigToHash(big.NewInt(v)) }

// returnTop is code that returns the word left on the stack by body.
func returnTop(body ...byte) hexutil.Bytes {
	return append(body, 0x60, 0x00, 0x52, 0x60, 0x20, 0x60, 0x00, 0xf3)
}

func (e *env) ethCall(t *testing.T, call, override obj) common.Hash {
	t.Helper()
	var ret hexutil.Bytes
	e.mustCall(t, &ret, "eth_call", call, "latest", override)
	if len(ret) != 32 {
		t.Fatalf("returned %x, want one word", []byte(ret))
	}
	return common.BytesToHash(ret)
}

func TestCallStateOverride(t *testing.T) {
	e := newEnv(t, envOpts{})
	empty := common.HexToAddress("0xabcdef0000000000000000000000000000000001")
	self := returnTop(0x47)                                       // SELFBALANCE
	create := returnTop(0x60, 0x00, 0x60, 0x00, 0x60, 0x00, 0xf0) // CREATE(0, 0, 0)
	slot := func(n int64) obj { return obj{"to": e.tc.Store, "data": hexutil.Bytes(word(n).Bytes())} }
	from, value := e.tc.Sender, hexutil.EncodeBig(big.NewInt(5))

	original := e.ethCall(t, slot(200), nil)
	if original == (common.Hash{}) {
		t.Fatal("test slot is empty")
	}
	cases := []struct {
		name           string
		call, override obj
		want           common.Hash
	}{
		{"code at an empty address", obj{"to": empty}, obj{empty.Hex(): obj{"code": returnTop(0x60, 0x2a)}}, word(42)},
		{"balance", obj{"to": empty}, obj{empty.Hex(): obj{"code": self, "balance": "0x7"}}, word(7)},
		{"balance pays for value", obj{"from": common.HexToAddress("0x9999"), "to": empty, "value": value},
			obj{empty.Hex(): obj{"code": self}, "0x0000000000000000000000000000000000009999": obj{"balance": "0x5"}}, word(5)},
		{"code keeps the verified balance", obj{"to": e.tc.Store}, obj{e.tc.Store.Hex(): obj{"code": self}}, word(1)},
		{"code keeps the verified storage", obj{"to": e.tc.Store},
			obj{e.tc.Store.Hex(): obj{"code": returnTop(0x60, 200, 0x54)}}, original},
		{"nonce", obj{"from": from, "to": empty}, obj{empty.Hex(): obj{"code": create, "nonce": "0x9"}},
			common.BytesToHash(crypto.CreateAddress(empty, 9).Bytes())},
		{"stateDiff", slot(200), obj{e.tc.Store.Hex(): obj{"stateDiff": obj{word(200).Hex(): word(77)}}}, word(77)},
		{"stateDiff keeps other slots", slot(200), obj{e.tc.Store.Hex(): obj{"stateDiff": obj{word(201).Hex(): word(77)}}}, original},
		{"state", slot(200), obj{e.tc.Store.Hex(): obj{"state": obj{word(200).Hex(): word(78)}}}, word(78)},
		{"state clears other slots", slot(200), obj{e.tc.Store.Hex(): obj{"state": obj{word(201).Hex(): word(78)}}}, common.Hash{}},
		{"empty state clears all slots", slot(200), obj{e.tc.Store.Hex(): obj{"state": obj{}}}, common.Hash{}},
		{"state keeps the verified balance", obj{"to": e.tc.Store},
			obj{e.tc.Store.Hex(): obj{"state": obj{}, "code": self}}, word(1)},
		{"unrelated override", slot(200), obj{empty.Hex(): obj{"balance": "0x1"}}, original},
	}
	for _, c := range cases {
		if got := e.ethCall(t, c.call, c.override); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
		// The override is gone with the call.
		if got := e.ethCall(t, slot(200), nil); got != original {
			t.Fatalf("%s: leaked into the next call: %s", c.name, got)
		}
	}
	var code hexutil.Bytes
	e.mustCall(t, &code, "eth_getCode", empty, "latest")
	var bal hexutil.Big
	e.mustCall(t, &bal, "eth_getBalance", empty, "latest")
	if len(code) != 0 || bal.ToInt().Sign() != 0 {
		t.Fatalf("overrides leaked: code %x balance %s", []byte(code), bal.ToInt())
	}
}

func TestCallOverridePrecompile(t *testing.T) {
	e := newEnv(t, envOpts{})
	identity, sha := common.HexToAddress("0x4"), common.HexToAddress("0x2")
	in := word(1234)
	override := obj{identity.Hex(): obj{"code": returnTop(0x60, 0x2a)}}
	if got := e.ethCall(t, obj{"to": identity, "data": hexutil.Bytes(in.Bytes())}, override); got != word(42) {
		t.Fatalf("overridden precompile returned %s", got)
	}
	plain := e.ethCall(t, obj{"to": sha, "data": hexutil.Bytes(in.Bytes())}, nil)
	if got := e.ethCall(t, obj{"to": sha, "data": hexutil.Bytes(in.Bytes())}, override); got != plain || got == (common.Hash{}) {
		t.Fatalf("other precompile returned %s, want %s", got, plain)
	}
	if got := e.ethCall(t, obj{"to": identity, "data": hexutil.Bytes(in.Bytes())}, nil); got != in {
		t.Fatalf("precompile still overridden in the next call: %s", got)
	}
	var gas hexutil.Uint64
	wantErr(t, e.call(t, &gas, "eth_estimateGas", obj{"to": identity}, "latest", override),
		"overriding precompile "+identity.Hex()+" is not supported by eth_estimateGas")
}

func TestEstimateGasStateOverride(t *testing.T) {
	e := newEnv(t, envOpts{})
	poor := common.HexToAddress("0x9999")
	call := obj{"from": poor, "to": e.tc.Store, "value": "0x1"}
	var gas hexutil.Uint64
	if err := e.call(t, &gas, "eth_estimateGas", call, "latest"); err == nil {
		t.Fatal("estimate without funds succeeded")
	}
	e.mustCall(t, &gas, "eth_estimateGas", call, "latest", obj{poor.Hex(): obj{"balance": "0x1"}})
	if gas < 21000 {
		t.Fatalf("gas = %d", gas)
	}
	// Writing a used slot costs less than writing an empty one.
	write := obj{"from": e.tc.Sender, "to": e.tc.Store, "data": hexutil.Bytes(testutil.StoreCall(word(200), word(5)))}
	var used, unused hexutil.Uint64
	e.mustCall(t, &used, "eth_estimateGas", write, "latest", nil)
	e.mustCall(t, &unused, "eth_estimateGas", write, "latest", obj{e.tc.Store.Hex(): obj{"state": obj{}}})
	if unused < used+15000 {
		t.Fatalf("gas with cleared storage = %d, without override %d", unused, used)
	}
}

func TestStateOverrideErrors(t *testing.T) {
	e := newEnv(t, envOpts{})
	a := e.tc.Store.Hex()
	for name, o := range map[string]any{
		"not an object":      []any{},
		"bad address":        obj{"0x12": obj{}},
		"bad balance":        obj{a: obj{"balance": 5}},
		"balance > 256 bits": obj{a: obj{"balance": "0x1" + common.Hash{}.Hex()[2:]}},
		"short slot":         obj{a: obj{"stateDiff": obj{"0x1": word(1)}}},
		"state and diff":     obj{a: obj{"state": obj{}, "stateDiff": obj{}}},
		"moved precompile":   obj{"0x0000000000000000000000000000000000000004": obj{"movePrecompileToAddress": a}},
	} {
		for _, method := range []string{"eth_call", "eth_estimateGas"} {
			var ret any
			err := e.call(t, &ret, method, obj{"to": a}, "latest", o)
			var ec rpc.Error
			if !errors.As(err, &ec) || ec.ErrorCode() != -32602 {
				t.Errorf("%s, %s: err = %v, want code -32602", method, name, err)
			}
		}
	}
}

// Overrides do not relax verification of anything else the call reads.
func TestStateOverrideStillVerifies(t *testing.T) {
	e := newEnv(t, envOpts{corrupt: true})
	var ret hexutil.Bytes
	err := e.call(t, &ret, "eth_call", obj{"to": e.tc.Store, "data": hexutil.Bytes(word(200).Bytes())}, "latest",
		obj{e.tc.Store.Hex(): obj{"stateDiff": obj{word(201).Hex(): word(1)}}})
	if err == nil {
		t.Fatalf("call on corrupted state returned %x", []byte(ret))
	}
}

func TestStateOverrideConcurrent(t *testing.T) {
	e := newEnv(t, envOpts{})
	var wg sync.WaitGroup
	for i := int64(1); i <= 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var ret hexutil.Bytes
			err := e.call(t, &ret, "eth_call", obj{"to": e.tc.Store, "data": hexutil.Bytes(word(200).Bytes())}, "latest",
				obj{e.tc.Store.Hex(): obj{"stateDiff": obj{word(200).Hex(): word(i)}}})
			if err != nil || common.BytesToHash(ret) != word(i) {
				t.Errorf("call %d: %x, %v", i, []byte(ret), err)
			}
		}()
	}
	wg.Wait()
}
