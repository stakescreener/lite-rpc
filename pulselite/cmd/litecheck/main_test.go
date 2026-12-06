package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pulsechainlite/pulselite/internal/disk"
)

var (
	buildOnce sync.Once
	buildDir  string
	buildBin  string
	buildErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if buildDir != "" {
		os.RemoveAll(buildDir)
	}
	os.Exit(code)
}

// binary builds the command once with coverage instrumentation into a
// temporary directory outside the repository.
func binary(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		if buildDir, buildErr = os.MkdirTemp("", "litecheck-cover"); buildErr != nil {
			return
		}
		buildBin = filepath.Join(buildDir, "litecheck")
		cmd := exec.Command("go", "build", "-cover", "-o", buildBin, ".")
		cmd.Env = append(os.Environ(), "GOFLAGS=-mod=vendor", "GOPROXY=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			buildErr = fmt.Errorf("go build -cover: %v\n%s", err, out)
		}
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	return buildBin
}

// runBin runs the binary and returns its exit code, stdout and stderr.
// Coverage counters go to $CMD_GOCOVERDIR when set (so runs can be merged),
// else to a test directory.
func runBin(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	dir := os.Getenv("CMD_GOCOVERDIR")
	if dir == "" {
		dir = t.TempDir()
	}
	bin := binary(t) // built before the timeout starts
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GOCOVERDIR=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "GOCOVERDIR="+dir)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if _, ok := err.(*exec.ExitError); err != nil && !ok {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()
}

// rpcServer answers single JSON-RPC requests with results[method], or with
// a method-not-found error for methods it does not know.
func rpcServer(t *testing.T, results func(method string, params []json.RawMessage) (any, bool)) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if res, ok := results(req.Method, req.Params); ok {
			resp["result"] = res
		} else {
			resp["error"] = map[string]any{"code": -32601, "message": "no " + req.Method}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestUsageAndSubcommands exits 2 with the usage line without arguments and
// 1 for an unknown subcommand.
func TestUsageAndSubcommands(t *testing.T) {
	code, _, stderr := runBin(t)
	if want := "usage: litecheck compare|disk|load|health [flags]\n"; code != 2 || stderr != want {
		t.Fatalf("no args: exit %d, %q; want exit 2, %q", code, stderr, want)
	}
	code, _, stderr = runBin(t, "bogus")
	if want := "FAIL: unknown subcommand bogus\n"; code != 1 || stderr != want {
		t.Fatalf("bogus: exit %d, %q; want exit 1, %q", code, stderr, want)
	}
}

// TestFlags exits 0 for -h and 2 for an unknown flag on every subcommand.
func TestFlags(t *testing.T) {
	for _, sub := range []string{"compare", "disk", "load", "health"} {
		code, _, stderr := runBin(t, sub, "-h")
		if code != 0 || !strings.HasPrefix(stderr, "Usage of "+sub+":\n") {
			t.Fatalf("%s -h: exit %d, %q; want exit 0 and the %s usage", sub, code, stderr, sub)
		}
		code, _, stderr = runBin(t, sub, "-bogus")
		if code != 2 || !strings.HasPrefix(stderr, "flag provided but not defined: -bogus\n") {
			t.Fatalf("%s -bogus: exit %d, %q; want exit 2 and the unknown flag", sub, code, stderr)
		}
	}
}

// TestDisk reports usage against the target and fails over the hard limit;
// it appends one CSV row per run below a header written once.
func TestDisk(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "data"), make([]byte, 5000), 0o644)
	used := disk.Usage(dir)
	if used == 0 {
		t.Fatal("test file not measured")
	}
	row := fmt.Sprintf("%-28s %10.3f GB\n", dir, float64(used)/1e9)

	code, stdout, _ := runBin(t, "disk", "-dirs", dir, "-limit", "1GB", "-target", "1MB")
	if code != 0 || !strings.HasPrefix(stdout, row) || !strings.HasSuffix(stdout, "OK: within target\n") {
		t.Fatalf("within target: exit %d, %q", code, stdout)
	}
	if want := "(target 0.0 GB, hard limit 1.0 GB, fs free "; !strings.Contains(stdout, want) {
		t.Fatalf("total line missing %q: %q", want, stdout)
	}

	csv := filepath.Join(t.TempDir(), "sub", "usage.csv")
	for i := 0; i < 2; i++ {
		code, stdout, _ = runBin(t, "disk", "-dirs", dir, "-limit", "1GB", "-target", "1B", "-csv", csv)
		if code != 0 || !strings.HasSuffix(stdout, "WARN: above steady-state target\n") {
			t.Fatalf("above target: exit %d, %q", code, stdout)
		}
	}
	data, err := os.ReadFile(csv)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 3 || lines[0] != "timestamp,"+dir+",total" {
		t.Fatalf("csv %q; want a header and two rows", data)
	}
	for _, l := range lines[1:] {
		if want := fmt.Sprintf(",%d,%d", used, used); !strings.HasSuffix(l, want) {
			t.Fatalf("csv row %q; want suffix %q", l, want)
		}
	}

	code, _, stderr := runBin(t, "disk", "-dirs", dir, "-limit", "1B")
	if want := fmt.Sprintf("FAIL: disk usage %.3f GB exceeds hard limit 0.0 GB\n", float64(used)/1e9); code != 1 || stderr != want {
		t.Fatalf("over limit: exit %d, %q; want exit 1, %q", code, stderr, want)
	}
	code, _, stderr = runBin(t, "disk", "-dirs", dir, "-limit", "lots")
	if want := "FAIL: invalid size \"lots\"\n"; code != 1 || stderr != want {
		t.Fatalf("bad limit: exit %d, %q; want exit 1, %q", code, stderr, want)
	}
}

// TestHealth prints the health document as compact JSON and fails on an
// undecodable answer or an unreachable endpoint.
func TestHealth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			fmt.Fprint(w, `{"mode": "rpc", "head": 5}`)
			return
		}
		fmt.Fprint(w, "not json")
	}))
	defer srv.Close()

	code, stdout, _ := runBin(t, "health", "-url", srv.URL+"/health")
	if want := `{"head":5,"mode":"rpc"}` + "\n"; code != 0 || stdout != want {
		t.Fatalf("health: exit %d, %q; want exit 0, %q", code, stdout, want)
	}
	code, _, stderr := runBin(t, "health", "-url", srv.URL+"/other")
	if want := "FAIL: invalid character 'o' in literal null (expecting 'u')\n"; code != 1 || stderr != want {
		t.Fatalf("not json: exit %d, %q; want exit 1, %q", code, stderr, want)
	}
	code, _, stderr = runBin(t, "health", "-url", "ftp://127.0.0.1/health")
	if want := "FAIL: Get \"ftp://127.0.0.1/health\": unsupported protocol scheme \"ftp\"\n"; code != 1 || stderr != want {
		t.Fatalf("bad scheme: exit %d, %q; want exit 1, %q", code, stderr, want)
	}
}

// TestLoad counts successful and failed requests and fails when more than
// one in twenty requests fail.
func TestLoad(t *testing.T) {
	ok := rpcServer(t, func(string, []json.RawMessage) (any, bool) { return "0x1", true })
	code, stdout, _ := runBin(t, "load", "-rpc", ok, "-n", "30", "-concurrency", "3", "-seed", "1")
	if code != 0 || !strings.HasPrefix(stdout, "load: 30 ok, 0 failed in ") {
		t.Fatalf("load: exit %d, %q; want exit 0 and 30 ok", code, stdout)
	}

	// Only eth_getBalance answers: every third request succeeds.
	some := rpcServer(t, func(m string, _ []json.RawMessage) (any, bool) { return "0x1", m == "eth_getBalance" })
	code, stdout, stderr := runBin(t, "load", "-rpc", some, "-n", "30", "-concurrency", "2")
	if code != 1 || !strings.HasPrefix(stdout, "load: 10 ok, 20 failed in ") || stderr != "FAIL: too many failures: 20\n" {
		t.Fatalf("failing load: exit %d, %q, %q; want exit 1, 10 ok and 20 failed", code, stdout, stderr)
	}

	code, _, stderr = runBin(t, "load", "-rpc", "ftp://127.0.0.1")
	if want := "FAIL: no known transport for URL scheme \"ftp\"\n"; code != 1 || stderr != want {
		t.Fatalf("bad scheme: exit %d, %q; want exit 1, %q", code, stderr, want)
	}
}

// chainNode answers the methods compare uses for a block with six
// transactions between the same two accounts. A method in fail gets an
// error; one in override gets that answer instead.
func chainNode(t *testing.T, override map[string]any, fail map[string]bool) string {
	t.Helper()
	tx := map[string]any{
		"hash": "0x00000000000000000000000000000000000000000000000000000000000000cc",
		"from": "0x00000000000000000000000000000000000000f1",
		"to":   "0x00000000000000000000000000000000000000f2",
	}
	return rpcServer(t, func(m string, _ []json.RawMessage) (any, bool) {
		if fail[m] {
			return nil, false
		}
		if v, ok := override[m]; ok {
			return v, true
		}
		switch m {
		case "eth_blockNumber":
			return "0xa", true
		case "eth_getBlockByNumber":
			return map[string]any{
				"hash":         "0x00000000000000000000000000000000000000000000000000000000000000bb",
				"miner":        "0x00000000000000000000000000000000000000c0",
				"transactions": []any{tx, tx, tx, tx, tx, tx},
			}, true
		case "eth_getBalance":
			return "0x10", true
		case "eth_getTransactionCount", "eth_estimateGas":
			return "0x5208", true
		case "eth_getCode", "eth_call":
			return "0x", true
		case "eth_getStorageAt":
			return "0x0000000000000000000000000000000000000000000000000000000000000000", true
		case "eth_getLogs":
			return []any{}, true
		case "eth_getTransactionReceipt":
			return map[string]any{"status": "0x1", "gasUsed": "0x5208", "logs": []any{}, "blockHash": "0x00000000000000000000000000000000000000000000000000000000000000bb"}, true
		case "eth_chainId":
			return "0x171", true
		}
		return nil, false
	})
}

// TestCompare passes when every answer matches the reference, counts each
// mismatching answer, skips methods the reference fails, and fails when the
// local node has no head.
func TestCompare(t *testing.T) {
	ref := chainNode(t, nil, nil)

	code, stdout, _ := runBin(t, "compare", "-local", chainNode(t, nil, nil), "-ref", ref)
	if code != 0 || !strings.HasPrefix(stdout, "local head 10, reference head 10, comparing at block 8\nsampling 6 accounts from block 8 (6 txs)\n") ||
		!strings.HasSuffix(stdout, "\nPASS: all compared results match the reference node\n") {
		t.Fatalf("matching nodes: exit %d, %q", code, stdout)
	}

	// Six sampled accounts: three fixed ones, the miner, the sender and the recipient.
	code, stdout, stderr := runBin(t, "compare", "-local", chainNode(t, map[string]any{"eth_getBalance": "0x11"}, nil), "-ref", ref)
	if code != 1 || stderr != "FAIL: 6 mismatches\n" || !strings.Contains(stdout, fmt.Sprintf("%-36s %7d %9d", "eth_getBalance", 6, 6)) {
		t.Fatalf("balance mismatch: exit %d, %q, %q; want exit 1 and 6 mismatches", code, stdout, stderr)
	}

	// Within 3%, a lower local gas estimate matches. Long local code is
	// truncated in the samples; a numeric chain ID and other logs mismatch.
	logA := map[string]any{"transactionHash": "0x00000000000000000000000000000000000000000000000000000000000000cc", "logIndex": "0x0", "address": "0x00000000000000000000000000000000000000a1"}
	logB := map[string]any{"transactionHash": "0x00000000000000000000000000000000000000000000000000000000000000cc", "logIndex": "0x0", "address": "0x00000000000000000000000000000000000000b2"}
	drift := chainNode(t, map[string]any{"eth_getCode": "0x" + strings.Repeat("60", 100), "eth_estimateGas": "0x5000", "eth_chainId": 369, "eth_getLogs": []any{logB}}, nil)
	code, stdout, stderr = runBin(t, "compare", "-local", drift, "-ref", chainNode(t, map[string]any{"eth_getLogs": []any{logA}}, nil))
	if code != 1 || stderr != "FAIL: 8 mismatches\n" || !strings.Contains(stdout, "local=\"0x"+strings.Repeat("60", 58)+"6... err=<nil>") ||
		!strings.Contains(stdout, fmt.Sprintf("%-36s %7d %9d", "eth_estimateGas", 6, 0)) ||
		!strings.Contains(stdout, fmt.Sprintf("%-36s %7d %9d", "eth_getTransactionReceipt", 5, 0)) {
		t.Fatalf("drift: exit %d, %q, %q; want exit 1 and 8 mismatches", code, stdout, stderr)
	}

	// An undecodable local gas estimate and extra local logs mismatch.
	code, stdout, stderr = runBin(t, "compare", "-local", chainNode(t, map[string]any{"eth_estimateGas": "nope", "eth_getLogs": []any{logB, logB}}, nil), "-ref", ref)
	if code != 1 || stderr != "FAIL: 7 mismatches\n" || !strings.Contains(stdout, fmt.Sprintf("%-36s %7d %9d", "eth_getLogs", 1, 1)) {
		t.Fatalf("bad estimate: exit %d, %q, %q; want exit 1 and 7 mismatches", code, stdout, stderr)
	}

	// The reference fails eth_getLogs: the check is not counted.
	noLogs := chainNode(t, nil, map[string]bool{"eth_getLogs": true})
	code, stdout, _ = runBin(t, "compare", "-local", chainNode(t, nil, nil), "-ref", noLogs, "-accounts", "4", "-lag", "0")
	if code != 0 || !strings.Contains(stdout, "comparing at block 10\nsampling 4 accounts") ||
		!strings.Contains(stdout, fmt.Sprintf("%-36s %7d %9d", "eth_getLogs", 0, 0)) {
		t.Fatalf("reference failure: exit %d, %q", code, stdout)
	}

	// The local node fails eth_getBalance at latest: one local-only failure.
	noLatest := chainNode(t, nil, map[string]bool{"eth_getBalance": true})
	code, stdout, stderr = runBin(t, "compare", "-local", noLatest, "-ref", noLatest, "-accounts", "4")
	if code != 1 || stderr != "FAIL: 1 mismatches\n" || !strings.Contains(stdout, "     no eth_getBalance\n") {
		t.Fatalf("local latest failure: exit %d, %q, %q", code, stdout, stderr)
	}

	noHead := chainNode(t, nil, map[string]bool{"eth_blockNumber": true})
	code, _, stderr = runBin(t, "compare", "-local", noHead, "-ref", ref)
	if want := "FAIL: local eth_blockNumber: no eth_blockNumber\n"; code != 1 || stderr != want {
		t.Fatalf("no head: exit %d, %q; want exit 1, %q", code, stderr, want)
	}

	for _, args := range [][]string{{"-local", "ftp://127.0.0.1", "-ref", ref}, {"-local", ref, "-ref", "ftp://127.0.0.1"}} {
		code, _, stderr = runBin(t, append([]string{"compare"}, args...)...)
		if want := "FAIL: no known transport for URL scheme \"ftp\"\n"; code != 1 || stderr != want {
			t.Fatalf("%v: exit %d, %q; want exit 1, %q", args, code, stderr, want)
		}
	}
}
