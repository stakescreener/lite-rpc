package config

import (
	"testing"
	"time"
)

func TestUpstreamRequestTimeout(t *testing.T) {
	cases := []struct {
		args []string
		want time.Duration
	}{
		{nil, 20 * time.Second},
		{[]string{"--upstream.hybrid"}, 20 * time.Second},
		{[]string{"--mode", "full", "--experimental.validator"}, 8 * time.Second},
		{[]string{"--upstream.hybrid", "--upstream.timeout", "45s"}, 45 * time.Second},
		{[]string{"--upstream.timeout", "3s"}, 3 * time.Second},
	}
	for _, c := range cases {
		cfg, err := Parse(c.args)
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.UpstreamRequestTimeout(); got != c.want {
			t.Errorf("%v: timeout %v, want %v", c.args, got, c.want)
		}
	}
	t.Setenv("PULSELITE_UPSTREAM_TIMEOUT", "30s")
	if cfg, err := Parse(nil); err != nil || cfg.UpstreamRequestTimeout() != 30*time.Second {
		t.Fatalf("PULSELITE_UPSTREAM_TIMEOUT=30s not applied (err %v)", err)
	}
	if _, err := Parse([]string{"--upstream.timeout", "-1s"}); err == nil {
		t.Fatal("negative timeout accepted")
	}
}

func TestUpstreamHybrid(t *testing.T) {
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.UpstreamHybrid {
		t.Fatal("hybrid mode is on by default")
	}
	t.Setenv("PULSELITE_RPC_UPSTREAM_HYBRID_MODE", "true")
	if cfg, err = Parse(nil); err != nil || !cfg.UpstreamHybrid {
		t.Fatalf("PULSELITE_RPC_UPSTREAM_HYBRID_MODE=true: hybrid = %v, err = %v", cfg != nil && cfg.UpstreamHybrid, err)
	}
	if cfg, err = Parse([]string{"--upstream.hybrid=false"}); err != nil || cfg.UpstreamHybrid {
		t.Fatalf("--upstream.hybrid=false does not override the environment")
	}
}
