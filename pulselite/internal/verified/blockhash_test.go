package verified_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/pulsechainlite/pulselite/internal/upstream"
	"github.com/pulsechainlite/pulselite/internal/verified"
)

// blockEth records the block argument of each state call it answers.
type blockEth struct {
	mu     sync.Mutex
	blocks map[string]json.RawMessage
}

func (e *blockEth) record(method string, block json.RawMessage) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.blocks[method] = block
}

func (e *blockEth) GetProof(_ common.Address, _ []string, block json.RawMessage) (map[string]any, error) {
	e.record("eth_getProof", block)
	return map[string]any{}, nil
}

func (e *blockEth) GetCode(_ common.Address, block json.RawMessage) (hexutil.Bytes, error) {
	e.record("eth_getCode", block)
	return hexutil.Bytes{}, nil
}

func (e *blockEth) CreateAccessList(_ json.RawMessage, block json.RawMessage) (map[string]any, error) {
	e.record("eth_createAccessList", block)
	return map[string]any{"accessList": []any{}}, nil
}

// RPCBackend names the block by hash (EIP-1898), so the upstream answers for
// that exact block even if another block now has its number.
func TestRPCBackendSelectsBlockByHash(t *testing.T) {
	eth := &blockEth{blocks: map[string]json.RawMessage{}}
	srv := rpc.NewServer()
	srv.RegisterName("eth", eth)
	t.Cleanup(srv.Stop)
	b := &verified.RPCBackend{Pool: upstream.NewPoolFromClients(map[string]*rpc.Client{"fake": rpc.DialInProc(srv)})}
	at := verified.BlockRef{Hash: common.HexToHash("0xabcd"), Number: 7}
	ctx := context.Background()
	addr := common.HexToAddress("0x1234")
	if _, err := b.Proofs(ctx, at, []verified.ProofRequest{{Address: addr}}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Codes(ctx, at, []verified.CodeRequest{{Address: addr, Hash: types.EmptyCodeHash}}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.AccessLists(ctx, at, []verified.CallHint{{From: addr}}); err != nil {
		t.Fatal(err)
	}
	want := `{"blockHash":"` + at.Hash.Hex() + `"}`
	for _, m := range []string{"eth_getProof", "eth_getCode", "eth_createAccessList"} {
		if got := string(eth.blocks[m]); got != want {
			t.Errorf("%s: block %s, want %s", m, got, want)
		}
	}
}
