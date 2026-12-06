package rpcapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
)

// fakeUpstream records forwarded requests and answers with result or err.
type fakeUpstream struct {
	result string // JSON
	err    error
	method string
	params []json.RawMessage
}

func (f *fakeUpstream) forward(_ context.Context, result any, method string, args ...any) error {
	f.method, f.params = method, nil
	for _, a := range args {
		raw, err := json.Marshal(a)
		if err != nil {
			return err
		}
		f.params = append(f.params, raw)
	}
	if f.err != nil {
		return f.err
	}
	return json.Unmarshal([]byte(f.result), result)
}

// rpcErr is a JSON-RPC error as an upstream returns it.
type rpcErr struct {
	msg  string
	code int
	data any
}

func (e *rpcErr) Error() string  { return e.msg }
func (e *rpcErr) ErrorCode() int { return e.code }
func (e *rpcErr) ErrorData() any { return e.data }

func TestHybridCallForwarded(t *testing.T) {
	e := newEnv(t, envOpts{})
	up := &fakeUpstream{result: `"0x2a"`}
	e.b.Forward = up.forward
	var ret hexutil.Bytes
	// Block 100 is outside the local window: only the upstream can answer.
	e.mustCall(t, &ret, "eth_call", map[string]any{"to": e.tc.Store}, "0x64")
	if hexutil.Encode(ret) != "0x2a" {
		t.Fatalf("result %x, want the upstream's 0x2a", ret)
	}
	if up.method != "eth_call" || len(up.params) != 2 {
		t.Fatalf("forwarded %s with %d params", up.method, len(up.params))
	}
	if strings.Contains(string(up.params[0]), "null") || !strings.Contains(string(up.params[0]), `"to"`) {
		t.Errorf("call object %s: want only the fields that were set", up.params[0])
	}
	if string(up.params[1]) != `"0x64"` {
		t.Errorf("block %s, want \"0x64\"", up.params[1])
	}
}

func TestHybridCallRevertPassedOn(t *testing.T) {
	e := newEnv(t, envOpts{})
	revert := &rpcErr{msg: "execution reverted: boom", code: 3, data: "0x08c379a0"}
	e.b.Forward = (&fakeUpstream{err: fmt.Errorf("upstream rpc.example: %w", revert)}).forward
	var ret hexutil.Bytes
	err := e.call(t, &ret, "eth_call", map[string]any{"to": e.tc.Store}, "0x64")
	wantErr(t, err, "execution reverted: boom")
	var ec rpc.Error
	if !errors.As(err, &ec) || ec.ErrorCode() != 3 {
		t.Fatalf("error code = %v, want 3", ec)
	}
	var de rpc.DataError
	if !errors.As(err, &de) || de.ErrorData() != "0x08c379a0" {
		t.Fatalf("error data = %v, want the revert data", de)
	}
}

func TestHybridCallFallsBackToVerifiedState(t *testing.T) {
	e := newEnv(t, envOpts{})
	call := map[string]any{"to": e.tc.Store}
	var want, got hexutil.Bytes
	e.mustCall(t, &want, "eth_call", call, "latest")

	e.b.Forward = (&fakeUpstream{err: errors.New("upstream rpc.example: timeout")}).forward
	e.mustCall(t, &got, "eth_call", call, "latest")
	if hexutil.Encode(got) != hexutil.Encode(want) {
		t.Fatalf("fallback result %x, want the verified %x", got, want)
	}
	// Outside the window both fail: the error says why the upstream did.
	err := e.call(t, &got, "eth_call", call, "0x64")
	if err == nil || !strings.Contains(err.Error(), ErrNotInWindow.Error()) || !strings.Contains(err.Error(), "(upstream: upstream rpc.example: timeout)") {
		t.Fatalf("err = %v, want the window error with the upstream's", err)
	}
}

// Outside the window an upstream's JSON-RPC error is the answer: it is passed
// on with its code instead of the lite node's window error.
func TestHybridUpstreamErrorOutsideWindow(t *testing.T) {
	e, _ := logsEnv(t, 1024)
	e.b.Forward = (&fakeUpstream{err: fmt.Errorf("upstream rpc.example: %w", &rpcErr{msg: "header not found", code: -32000})}).forward
	var ret hexutil.Bytes
	err := e.call(t, &ret, "eth_call", map[string]any{"to": addrA}, "0x64")
	wantErr(t, err, "header not found")

	limit := &rpcErr{msg: "query returned more than 10000 results", code: -32005}
	e.b.Forward = (&fakeUpstream{err: fmt.Errorf("upstream rpc.example: %w", limit)}).forward
	_, err = getLogs(t, e, map[string]any{"blockHash": "0x" + strings.Repeat("ab", 32)})
	wantErr(t, err, "query returned more than 10000 results")
	var ec rpc.Error
	if !errors.As(err, &ec) || ec.ErrorCode() != -32005 {
		t.Fatalf("error code = %v, want the upstream's -32005", ec)
	}
}

func TestHybridGetLogs(t *testing.T) {
	e, _ := logsEnv(t, 1024)
	q := map[string]any{"fromBlock": "0x1", "address": addrB}
	want, err := getLogs(t, e, q)
	if err != nil {
		t.Fatal(err)
	}

	up := &fakeUpstream{result: `[]`}
	e.b.Forward = up.forward
	got, err := getLogs(t, e, q)
	if err != nil || len(got) != 0 {
		t.Fatalf("forwarded logs %v, %v: want the upstream's empty list", got, err)
	}
	if up.method != "eth_getLogs" || len(up.params) != 1 {
		t.Fatalf("forwarded %s with %d params", up.method, len(up.params))
	}
	var filter map[string]json.RawMessage
	if err := json.Unmarshal(up.params[0], &filter); err != nil {
		t.Fatal(err)
	}
	if string(filter["fromBlock"]) != `"0x1"` || filter["address"] == nil || filter["blockHash"] != nil || filter["topics"] != nil {
		t.Errorf("filter %s: want fromBlock and address only", up.params[0])
	}

	up.err = errors.New("upstream rpc.example: timeout")
	got, err = getLogs(t, e, q)
	if err != nil || len(got) != len(want) {
		t.Fatalf("fallback logs %v, %v: want the window's %v", got, err, want)
	}
}
