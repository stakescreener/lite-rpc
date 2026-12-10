package rpcapi

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
)

// eth_call with state or block overrides is forwarded with every override
// in its place (an empty state override before block overrides), and a
// block hash as an EIP-1898 object.
func TestHybridCallForwardsOverridesAndBlockHash(t *testing.T) {
	hash := "0x" + common.Bytes2Hex(bytes.Repeat([]byte{0xab}, 32))
	state := map[string]any{"0x00000000000000000000000000000000000000aa": map[string]any{"balance": "0x1"}}
	block := map[string]any{"number": "0x10"}
	cases := []struct {
		name   string
		args   []any
		params []string // forwarded after the call object
	}{
		{"hash", []any{map[string]any{"blockHash": hash}},
			[]string{`{"blockHash":"` + hash + `","requireCanonical":false}`}},
		{"canonical hash and state", []any{map[string]any{"blockHash": hash, "requireCanonical": true}, state},
			[]string{`{"blockHash":"` + hash + `","requireCanonical":true}`, `{"0x00000000000000000000000000000000000000aa":{"balance":"0x1"}}`}},
		{"block overrides only", []any{"latest", nil, block},
			[]string{`"latest"`, `{}`, `{"number":"0x10"}`}},
		{"both", []any{"0x64", state, block},
			[]string{`"0x64"`, `{"0x00000000000000000000000000000000000000aa":{"balance":"0x1"}}`, `{"number":"0x10"}`}},
		{"no block", nil, []string{`"latest"`}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, envOpts{})
			up := &fakeUpstream{result: `"0x2a"`}
			e.b.Forward = up.forward
			var ret hexutil.Bytes
			e.mustCall(t, &ret, "eth_call", append([]any{map[string]any{"to": e.tc.Store}}, c.args...)...)
			if hexutil.Encode(ret) != "0x2a" || len(up.params) != 1+len(c.params) {
				t.Fatalf("result %x, %d params %s; want 0x2a and %d params", ret, len(up.params), up.params, 1+len(c.params))
			}
			for i, want := range c.params {
				if got := string(up.params[1+i]); got != want {
					t.Errorf("param %d = %s, want %s", 1+i, got, want)
				}
			}
		})
	}
	if got := rawOrEmpty(nil); string(got) != "{}" {
		t.Errorf("rawOrEmpty(nil) = %s, want {}", got)
	}
}

// FuzzWithoutNulls: dropping the null members of a call object or a log
// filter never changes what it says, and leaves no null member.
func FuzzWithoutNulls(f *testing.F) {
	for _, s := range []string{
		`{"to":"0x00000000000000000000000000000000000000aa","data":"0x01","gas":null}`,
		`{"from":"0x00000000000000000000000000000000000000bb","value":"0x10","accessList":[]}`,
		`{"fromBlock":"0x1","toBlock":"latest","address":["0x00000000000000000000000000000000000000aa"],"topics":[null,["0x01"]]}`,
		`{"blockHash":null,"address":null,"topics":null}`,
		`{}`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data string) {
		var call TransactionArgs
		if json.Unmarshal([]byte(data), &call) == nil {
			var back TransactionArgs
			sameAfterNulls(t, call, &back)
		}
		var q FilterQuery
		if json.Unmarshal([]byte(data), &q) == nil {
			var back FilterQuery
			sameAfterNulls(t, q, &back)
		}
	})
}

func sameAfterNulls[T any](t *testing.T, v T, back *T) {
	t.Helper()
	m, err := withoutNulls(v)
	if err != nil {
		t.Fatalf("withoutNulls(%+v): %v", v, err)
	}
	for k, x := range m {
		if string(x) == "null" {
			t.Fatalf("member %q is still null", k)
		}
	}
	enc, _ := json.Marshal(m)
	if err := json.Unmarshal(enc, back); err != nil {
		t.Fatalf("%s does not decode: %v", enc, err)
	}
	want, _ := json.Marshal(v)
	got, _ := json.Marshal(*back)
	if !bytes.Equal(want, got) {
		t.Fatalf("without nulls %s, want %s", got, want)
	}
}

// FuzzBlockParam: the forwarded block selector names the same block as the
// client's: the same number or tag, or the same hash and requireCanonical.
func FuzzBlockParam(f *testing.F) {
	for _, s := range []string{`"latest"`, `"0x64"`, `"pending"`, `"finalized"`, `"safe"`, `"earliest"`, `100`,
		`{"blockNumber":"0x10"}`, `{"blockHash":"0x` + common.Bytes2Hex(bytes.Repeat([]byte{1}, 32)) + `","requireCanonical":true}`,
		`"0x` + common.Bytes2Hex(bytes.Repeat([]byte{2}, 32)) + `"`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data string) {
		var in rpc.BlockNumberOrHash
		if in.UnmarshalJSON([]byte(data)) != nil {
			return
		}
		enc, err := json.Marshal(blockParam(&in))
		if err != nil {
			t.Fatalf("blockParam(%s): %v", data, err)
		}
		var out rpc.BlockNumberOrHash
		if err := out.UnmarshalJSON(enc); err != nil {
			t.Fatalf("blockParam(%s) = %s does not decode: %v", data, enc, err)
		}
		inN, inIsN := in.Number()
		outN, outIsN := out.Number()
		inH, _ := in.Hash()
		outH, _ := out.Hash()
		if inIsN != outIsN || inN != outN || (!inIsN && (inH != outH || in.RequireCanonical != out.RequireCanonical)) {
			t.Fatalf("blockParam(%s) = %s names another block", data, enc)
		}
	})
	if enc, _ := json.Marshal(blockParam(nil)); string(enc) != `"latest"` {
		f.Fatalf("blockParam(nil) = %s, want latest", enc)
	}
}
