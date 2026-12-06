package config

import "testing"

func TestMinTip(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     string
		args    []string
		chainID uint64
		want    uint64
	}{
		{"default on 369", "", nil, 369, 0},
		{"default on 943", "", nil, 943, 1_000_000},
		{"environment", "7", nil, 369, 7},
		{"flag over environment", "7", []string{"--rpc.mintip=9"}, 369, 9},
		{"off on 943", "", []string{"--rpc.mintip=0"}, 943, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PULSELITE_RPC_MINTIP", tc.env)
			cfg, err := Parse(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.MinTip(tc.chainID); got != tc.want {
				t.Fatalf("MinTip(%d) = %d, want %d", tc.chainID, got, tc.want)
			}
		})
	}
}

func TestMinTipBelowDefaultRejected(t *testing.T) {
	t.Setenv("PULSELITE_RPC_MINTIP", "")
	if _, err := Parse([]string{"--rpc.mintip=-2"}); err == nil {
		t.Fatal("rpc.mintip=-2 accepted")
	}
}
