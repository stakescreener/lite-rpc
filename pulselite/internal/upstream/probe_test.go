package upstream_test

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/pulsechainlite/pulselite/internal/upstream"
)

// probeEth answers eth_blockNumber with head and records the block of each
// eth_getProof call.
type probeEth struct {
	head   uint64
	blocks []string
}

func (e *probeEth) BlockNumber() hexutil.Uint64 { return hexutil.Uint64(e.head) }

func (e *probeEth) GetProof(_ common.Address, _ []string, block string) (map[string]any, error) {
	e.blocks = append(e.blocks, block)
	return map[string]any{}, nil
}

type probeWeb3 struct{}

func (probeWeb3) ClientVersion() string { return "Geth/v1.15.0" }

// Probe asks for a proof 64 blocks below the upstream's head, or at block 0
// when the head is lower than that.
func TestProbeProofBlock(t *testing.T) {
	for _, tc := range []struct {
		head uint64
		want string
	}{
		{head: 10, want: "0x0"},
		{head: 64, want: "0x0"},
		{head: 100, want: "0x24"},
	} {
		eth := &probeEth{head: tc.head}
		srv := rpc.NewServer()
		srv.RegisterName("eth", eth)
		srv.RegisterName("web3", probeWeb3{})
		p := upstream.NewPoolFromClients(map[string]*rpc.Client{"fake": rpc.DialInProc(srv)})
		p.Probe(context.Background())
		srv.Stop()
		if len(eth.blocks) != 1 || eth.blocks[0] != tc.want {
			t.Fatalf("head %d: probed eth_getProof at %v, want %s", tc.head, eth.blocks, tc.want)
		}
	}
}
