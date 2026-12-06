package status

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/pulsechainlite/pulselite/internal/chain"
)

// The dashboard names the data source from /api/status "source".
func TestSnapshotSource(t *testing.T) {
	ch, err := chain.Open("", params.PulseChainConfig, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()
	peers := func() (int, int) { return 1, 1 }
	cases := []struct {
		name string
		svc  *Service
		want string
	}{
		{"p2p by default", &Service{Chain: ch, Peers: peers}, "p2p"},
		{"upstream when no p2p", &Service{Chain: ch}, "upstream"},
		{"hybrid as set", &Service{Chain: ch, Peers: peers, Source: "hybrid"}, "hybrid"},
	}
	for _, c := range cases {
		if got := c.svc.Snapshot(context.Background()).Source; got != c.want {
			t.Errorf("%s: source %q, want %q", c.name, got, c.want)
		}
	}
}

// With a custom probe (upstream proxy mode) the check does not claim
// verified state.
func TestProbeCheckLabel(t *testing.T) {
	ch, err := chain.Open("", params.PulseChainConfig, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()
	label := func(s *Service) string {
		for _, c := range s.Snapshot(context.Background()).Checks {
			if c.ID == "state" {
				return c.Label
			}
		}
		return ""
	}
	if got := label(&Service{Chain: ch}); got != "Verified state reads working" {
		t.Errorf("verified label %q", got)
	}
	proxy := &Service{Chain: ch, Source: "upstream", Probe: func(context.Context, *types.Header) error { return nil }}
	if got := label(proxy); got != "Upstream RPC answering" {
		t.Errorf("proxy label %q, want Upstream RPC answering", got)
	}
}
