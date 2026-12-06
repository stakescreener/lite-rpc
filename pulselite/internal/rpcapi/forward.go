package rpcapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/rpc"
)

// Hybrid mode forwards eth_call and eth_getLogs to RPC upstreams: their
// answers are returned unverified, without the lite node's state and log
// windows. When every upstream fails, the request is served from verified
// state as in rpc mode.

// forwardCall sends eth_call to the upstreams. done is false when no
// upstream answered; the call is then executed on verified state.
func (api *EthAPI) forwardCall(ctx context.Context, args TransactionArgs, bnh *rpc.BlockNumberOrHash, overrides, blockOverrides *json.RawMessage) (out hexutil.Bytes, done bool, err error) {
	call, err := withoutNulls(args)
	if err != nil {
		return nil, false, err
	}
	params := []any{call, blockParam(bnh)}
	if given(overrides) || given(blockOverrides) {
		params = append(params, rawOrEmpty(overrides))
	}
	if given(blockOverrides) {
		params = append(params, rawOrEmpty(blockOverrides))
	}
	err = api.b.Forward(ctx, &out, "eth_call", params...)
	if err == nil {
		return out, true, nil
	}
	if rev := asRevert(err); rev != nil {
		// The upstream's answer: executing locally would repeat it slowly.
		return nil, true, rev
	}
	log.Debug("Upstream eth_call failed, executing on verified state", "err", err)
	return nil, false, err
}

// forwardLogs sends eth_getLogs to the upstreams. done is false when no
// upstream answered.
func (api *EthAPI) forwardLogs(ctx context.Context, q FilterQuery) (out json.RawMessage, done bool, err error) {
	filter, err := withoutNulls(q)
	if err != nil {
		return nil, false, err
	}
	if err = api.b.Forward(ctx, &out, "eth_getLogs", filter); err == nil {
		return out, true, nil
	}
	log.Debug("Upstream eth_getLogs failed, serving from the block window", "err", err)
	return nil, false, err
}

// withUpstream picks the error for a request that both the upstreams and
// the verified path failed. Outside the lite node's window the verified path
// cannot help: an upstream's JSON-RPC error (for example a block range limit)
// is the answer and is passed on with its code and data. Without one (the
// upstreams timed out or were unreachable), the window error names both.
func withUpstream(local, upstream error) error {
	if upstream == nil || !IsNotInWindow(local) {
		return local
	}
	if ue := asUpstreamError(upstream); ue != nil {
		return ue
	}
	return fmt.Errorf("%w (upstream: %v)", local, upstream)
}

// withoutNulls returns v's JSON object without null members: some providers
// reject explicit nulls for unset fields.
func withoutNulls(v any) (map[string]json.RawMessage, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	for k, x := range m {
		if string(x) == "null" {
			delete(m, k)
		}
	}
	return m, nil
}

// blockParam is a block selector in JSON-RPC form: a tag or number, or an
// EIP-1898 object for a block hash.
func blockParam(bnh *rpc.BlockNumberOrHash) any {
	if bnh == nil {
		return rpc.LatestBlockNumber
	}
	if n, ok := bnh.Number(); ok {
		return n
	}
	h, _ := bnh.Hash()
	return map[string]any{"blockHash": h, "requireCanonical": bnh.RequireCanonical}
}

func given(raw *json.RawMessage) bool {
	return raw != nil && len(*raw) > 0 && string(*raw) != "null"
}

func rawOrEmpty(raw *json.RawMessage) json.RawMessage {
	if given(raw) {
		return *raw
	}
	return json.RawMessage("{}")
}

// upstreamError passes an upstream's JSON-RPC error to the caller with its
// code and data.
type upstreamError struct {
	msg  string
	code int
	data any
}

func (e *upstreamError) Error() string  { return e.msg }
func (e *upstreamError) ErrorCode() int { return e.code }
func (e *upstreamError) ErrorData() any { return e.data }

// asUpstreamError returns the JSON-RPC error an upstream answered with, or
// nil if it did not answer (timeout, connection error).
func asUpstreamError(err error) *upstreamError {
	var re rpc.Error
	if !errors.As(err, &re) {
		return nil
	}
	out := &upstreamError{msg: re.Error(), code: re.ErrorCode()}
	var de rpc.DataError
	if errors.As(err, &de) {
		out.data = de.ErrorData()
	}
	return out
}

// asRevert returns err as an error to pass on if the upstream reported a
// reverted execution, and nil otherwise.
func asRevert(err error) error {
	ue := asUpstreamError(err)
	if ue == nil || (ue.code != 3 && !strings.Contains(strings.ToLower(ue.msg), "revert")) {
		return nil
	}
	return ue
}
