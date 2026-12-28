package config

import (
	"reflect"
	"testing"
	"time"
)

func TestParseFlags(t *testing.T) {
	cfg, err := Parse([]string{
		"--mode", "FULL", "--experimental.validator", "--datadir", "/data",
		"--rpc.addr", "127.0.0.1", "--rpc.port", "9545", "--rpc.corsdomain", " a.example , ,b.example ", "--rpc.vhosts", "localhost",
		"--authrpc.addr", "127.0.0.2", "--authrpc.port", "9551", "--authrpc.jwtsecret", "/jwt.hex",
		"--beacon", "http://cl:3500//", "--upstream", "https://u1.example,https://u2.example",
		"--p2p.port", "30304", "--p2p.maxpeers", "7", "--p2p.nat", "none", "--p2p.bootnodes", "enode://a,enode://b",
		"--metrics.addr", "", "--cache.max-bytes", "64MiB", "--blocks.window", "64", "--logs.window", "512",
		"--headers.window", "4096", "--state.window", "100", "--disk.limit", "2GB", "--disk.total-limit", "1TB",
		"--disk.watch", "/cl", "--disk.interval", "30s", "--disk.fail-hard=false", "--exec.deadline", "3s",
		"--exec.max-rounds", "9", "--exec.sibling-depth", "4", "--exec.prefetch-parallel", "8", "--rpc.gascap", "1000",
		"--rpc.evmtimeout", "2s", "--sleep-after", "45m", "--miner.gaslimit", "30000000", "--miner.extradata", "x", "--log.level", "debug",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := &Config{
		Mode: ModeFull, ExperimentalValidator: true, DataDir: "/data",
		RPCAddr: "127.0.0.1", RPCPort: 9545, RPCCors: []string{"a.example", "b.example"}, RPCVHosts: []string{"localhost"},
		AuthAddr: "127.0.0.2", AuthPort: 9551, JWTPath: "/jwt.hex", BeaconURL: "http://cl:3500",
		Upstreams: []string{"https://u1.example", "https://u2.example"},
		P2PPort:   30304, P2PMaxPeers: 7, P2PNAT: "none", SleepAfter: 45 * time.Minute, P2PBootnodes: []string{"enode://a", "enode://b"}, MetricsAdr: "",
		CacheMaxBytes: 64 << 20, BlocksWindow: 64, LogsWindow: 512, HeadersWindow: 4096, StateWindow: 100,
		DiskLimit: 2e9, DiskTotalLimit: 1e12, DiskWatch: []string{"/cl"}, DiskInterval: 30 * time.Second, DiskFailHard: false,
		ExecDeadline: 3 * time.Second, ExecMaxRounds: 9, BruteForceMax: 4, PrefetchPar: 8, RPCGasCap: 1000,
		RPCEVMTimeout: 2 * time.Second, MinerGasLimit: 30_000_000, MinerExtra: "x", LogLevel: "debug",
		RPCMinTip: -1,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("config =\n%+v\nwant\n%+v", cfg, want)
	}
	if !cfg.Mode.ServesRPC() || ModeValidator.ServesRPC() || !ModeRPC.ServesRPC() || ModeRPC.Executes() {
		t.Fatal("mode capabilities wrong")
	}
}

func TestParseEnvironment(t *testing.T) {
	for k, v := range map[string]string{
		"PULSELITE_MODE": "rpc", "PULSELITE_RPC_PORT": "9000", "PULSELITE_LOGS_WINDOW": "2048",
		"PULSELITE_DISK_FAIL_HARD": "false", "PULSELITE_DISK_INTERVAL": "15s", "PULSELITE_UPSTREAM": "https://u.example",
		"PULSELITE_EXEC_MAX_ROUNDS": "notanumber", "PULSELITE_HEADERS_WINDOW": "-1",
		"PULSELITE_EXPERIMENTAL_VALIDATOR": "maybe", "PULSELITE_EXEC_DEADLINE": "soon",
	} {
		t.Setenv(k, v)
	}
	cfg, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RPCPort != 9000 || cfg.LogsWindow != 2048 || cfg.DiskFailHard || cfg.DiskInterval != 15*time.Second ||
		len(cfg.Upstreams) != 1 || cfg.Upstreams[0] != "https://u.example" {
		t.Fatalf("environment not applied: %+v", cfg)
	}
	// Values that do not parse fall back to the defaults.
	if cfg.ExecMaxRounds != 40 || cfg.HeadersWindow != 8192 || cfg.ExperimentalValidator || cfg.ExecDeadline != 7*time.Second {
		t.Fatalf("bad environment values not ignored: rounds %d headers %d experimental %v deadline %v",
			cfg.ExecMaxRounds, cfg.HeadersWindow, cfg.ExperimentalValidator, cfg.ExecDeadline)
	}
	// Flags win over the environment.
	if cfg, err := Parse([]string{"--rpc.port", "1"}); err != nil || cfg.RPCPort != 1 {
		t.Fatalf("flag did not override the environment: %v", err)
	}
}

func TestParseErrors(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--nope"}, "flag provided but not defined: -nope"},
		{[]string{"--mode", "archive"}, `invalid mode "archive" (want rpc, validator or full)`},
		{[]string{"--cache.max-bytes", "lots"}, `cache.max-bytes: invalid size "lots"`},
		{[]string{"--disk.limit", "-5GB"}, `disk.limit: invalid size "-5GB"`},
		{[]string{"--disk.total-limit", "x1"}, `disk.total-limit: invalid size "x1"`},
		{[]string{"--cache.max-bytes", "8MiB"}, "cache.max-bytes must be at least 16MiB"},
		{[]string{"--cache.max-bytes", "3GiB"}, "cache.max-bytes (3221225472) must be below disk.limit (3221225472)"},
		{[]string{"--blocks.window", "10", "--logs.window", "10", "--headers.window", "100"}, "headers.window must be at least 300 (BLOCKHASH needs 256 ancestors)"},
		{[]string{"--exec.max-rounds", "1"}, "exec.max-rounds must be at least 2"},
	} {
		if _, err := Parse(c.args); err == nil || err.Error() != c.want {
			t.Errorf("%v: err = %v, want %s", c.args, err, c.want)
		}
	}
}

func TestWindowsRaisedToCoverEachOther(t *testing.T) {
	cfg, err := Parse([]string{"--blocks.window", "400", "--logs.window", "100", "--headers.window", "200"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LogsWindow != 400 || cfg.HeadersWindow != 400 {
		t.Fatalf("logs %d, headers %d; want both raised to the 400 block window", cfg.LogsWindow, cfg.HeadersWindow)
	}
}

func TestParseSize(t *testing.T) {
	for _, c := range []struct {
		in   string
		want uint64
	}{
		{"1073741824", 1 << 30},
		{"4GiB", 4 << 30},
		{"4gib", 4 << 30},
		{" 1.5 MiB ", 3 << 19},
		{"2TiB", 2 << 40},
		{"3KiB", 3 << 10},
		{"2TB", 2e12},
		{"500MB", 5e8},
		{"7KB", 7000},
		{"12B", 12},
		{"0", 0},
	} {
		if got, err := ParseSize(c.in); err != nil || got != c.want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"", "GiB", "-1", "-1KB", "1.5", "ten MB", "1e400GB"} {
		if _, err := ParseSize(bad); err == nil || err.Error() != `invalid size "`+bad+`"` {
			t.Errorf("ParseSize(%q) err = %v", bad, err)
		}
	}
}
