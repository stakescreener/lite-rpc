package p2pnet

import (
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/params"
)

func TestBuiltInNodes(t *testing.T) {
	seen := map[enode.ID]bool{}
	for _, url := range slices.Concat(params.PulseChainBootnodes, ExtraBootnodes, StatePeers) {
		n, err := enode.ParseV4(url)
		if err != nil {
			t.Fatalf("%s: %v", url, err)
		}
		if n.UDP() == 0 || !n.IPAddr().IsGlobalUnicast() || n.IPAddr().IsPrivate() {
			t.Errorf("%s cannot be reached over UDP", url)
		}
		if seen[n.ID()] {
			t.Errorf("%s is listed twice", url)
		}
		seen[n.ID()] = true
	}
}
