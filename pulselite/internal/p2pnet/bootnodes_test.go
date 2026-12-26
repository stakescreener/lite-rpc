package p2pnet

import (
	"testing"

	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/params"
)

func TestExtraBootnodes(t *testing.T) {
	seen := map[enode.ID]bool{}
	for _, url := range append(append([]string{}, params.PulseChainBootnodes...), ExtraBootnodes...) {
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
