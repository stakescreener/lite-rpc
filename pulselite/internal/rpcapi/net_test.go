package rpcapi

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
)

// net_peerCount answers the live number of connected eth peers.
func TestNetPeerCount(t *testing.T) {
	eth := 0
	srv := rpc.NewServer()
	srv.RegisterName("net", NewNetAPI(369, func() (int, int) { return eth, 1 }))
	t.Cleanup(srv.Stop)
	c := rpc.DialInProc(srv)
	for _, want := range []int{3, 7} {
		eth = want
		var got hexutil.Uint
		if err := c.CallContext(context.Background(), &got, "net_peerCount"); err != nil {
			t.Fatal(err)
		}
		if int(got) != want {
			t.Fatalf("net_peerCount %d, want %d", got, want)
		}
	}
}
