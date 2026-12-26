package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/p2p/enode"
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
		if buildDir, buildErr = os.MkdirTemp("", "pulselite-cover"); buildErr != nil {
			return
		}
		buildBin = filepath.Join(buildDir, "pulselite")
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

// command prepares a run of the binary. Coverage counters go to
// $CMD_GOCOVERDIR when set (so runs can be merged), else to a test directory.
// PULSELITE_* variables are dropped so only the flags configure the node.
func command(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	dir := os.Getenv("CMD_GOCOVERDIR")
	if dir == "" {
		dir = t.TempDir()
	}
	bin := binary(t) // built before the timeout starts
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, bin, args...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PULSELITE_") && !strings.HasPrefix(kv, "GOCOVERDIR=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "GOCOVERDIR="+dir)
	return cmd
}

// runBin runs the binary to completion and returns its exit code and the last
// line it wrote to stderr.
func runBin(t *testing.T, args ...string) (int, string) {
	t.Helper()
	cmd := command(t, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	err := cmd.Run()
	if _, ok := err.(*exec.ExitError); err != nil && !ok {
		t.Fatal(err)
	}
	// A background goroutine, such as the upstream probe, can log after the
	// fatal line, so return the last fatal line when there is one.
	lines := strings.Split(strings.TrimRight(stderr.String(), "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(lines[i], "fatal: ") {
			return cmd.ProcessState.ExitCode(), lines[i]
		}
	}
	return cmd.ProcessState.ExitCode(), lines[len(lines)-1]
}

// baseArgs points every listener at a free loopback port and the data, JWT
// and beacon settings at test-local places.
func baseArgs(t *testing.T, dataDir string) []string {
	t.Helper()
	beacon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	t.Cleanup(beacon.Close)
	return []string{
		"--datadir", dataDir, "--authrpc.jwtsecret", filepath.Join(dataDir, "jwt", "jwt.hex"),
		"--authrpc.addr", "127.0.0.1", "--authrpc.port", "0", "--rpc.addr", "127.0.0.1", "--rpc.port", "0",
		"--metrics.addr", "", "--beacon", beacon.URL, "--log.level", "warn",
	}
}

// upstreamArgs adds an opt-in RPC upstream on loopback that fails every call.
func upstreamArgs(t *testing.T, args []string) []string {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	t.Cleanup(up.Close)
	return append(args, "--upstream", up.URL)
}

// TestFlagErrors exits with status 1 and a fatal line for help, unknown
// flags and invalid settings, before anything is opened.
func TestFlagErrors(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--help"}, "fatal: flag: help requested"},
		{[]string{"--bogus"}, "fatal: flag provided but not defined: -bogus"},
		{[]string{"--mode", "archive"}, `fatal: invalid mode "archive" (want rpc, validator or full)`},
		{[]string{"--mode", "full"}, "fatal: validator and full modes are disabled in this release (blocks are not validated fast enough over p2p yet); use --mode=rpc, or set --experimental.validator / PULSELITE_EXPERIMENTAL_VALIDATOR=true to run them anyway"},
		{[]string{"--cache.max-bytes", "lots"}, `fatal: cache.max-bytes: invalid size "lots"`},
		{[]string{"--disk.limit", "1x"}, `fatal: disk.limit: invalid size "1x"`},
		{[]string{"--disk.total-limit", "-1GB"}, `fatal: disk.total-limit: invalid size "-1GB"`},
		{[]string{"--cache.max-bytes", "1MiB"}, "fatal: cache.max-bytes must be at least 16MiB"},
		{[]string{"--cache.max-bytes", "4GiB"}, "fatal: cache.max-bytes (4294967296) must be below disk.limit (3221225472)"},
		{[]string{"--headers.window", "100", "--logs.window", "100", "--blocks.window", "100"}, "fatal: headers.window must be at least 300 (BLOCKHASH needs 256 ancestors)"},
		{[]string{"--exec.max-rounds", "1"}, "fatal: exec.max-rounds must be at least 2"},
	} {
		code, last := runBin(t, tc.args...)
		if code != 1 || last != tc.want {
			t.Fatalf("%v: exit %d, %q; want exit 1, %q", tc.args, code, last, tc.want)
		}
	}
}

// TestStartupErrors exits with status 1 when a data store, the upstream
// list or the JWT secret cannot be used.
func TestStartupErrors(t *testing.T) {
	t.Run("data dir is a file", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		os.WriteFile(file, nil, 0o644)
		code, last := runBin(t, baseArgs(t, filepath.Join(file, "data"))...)
		if want := "fatal: mkdir " + file + ": not a directory"; code != 1 || last != want {
			t.Fatalf("exit %d, %q; want exit 1, %q", code, last, want)
		}
	})

	t.Run("cache is a file", func(t *testing.T) {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "cache"), nil, 0o644)
		code, last := runBin(t, append(baseArgs(t, dir), "--log.level", "debug")...)
		if code != 1 || !strings.HasPrefix(last, "fatal: open cache: ") {
			t.Fatalf("exit %d, %q; want exit 1 and an open cache error", code, last)
		}
	})

	t.Run("block window is a file", func(t *testing.T) {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "chain"), nil, 0o644)
		code, last := runBin(t, append(baseArgs(t, dir), "--log.level", "trace")...)
		if code != 1 || !strings.HasPrefix(last, "fatal: open block window: ") {
			t.Fatalf("exit %d, %q; want exit 1 and an open block window error", code, last)
		}
	})

	t.Run("unsupported upstream scheme", func(t *testing.T) {
		code, last := runBin(t, append(baseArgs(t, t.TempDir()), "--upstream", "ftp://upstream.invalid")...)
		if want := `fatal: upstream upstream.invalid: no known transport for URL scheme "ftp"`; code != 1 || last != want {
			t.Fatalf("exit %d, %q; want exit 1, %q", code, last, want)
		}
	})

	t.Run("bad bootnode", func(t *testing.T) {
		code, last := runBin(t, append(baseArgs(t, t.TempDir()), "--p2p.bootnodes", "enode://nope")...)
		if code != 1 || !strings.HasPrefix(last, `fatal: bootnode "enode://nope": `) {
			t.Fatalf("exit %d, %q; want exit 1 and a bootnode error", code, last)
		}
	})

	t.Run("deposit store is a file", func(t *testing.T) {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "deposits"), nil, 0o644)
		args := upstreamArgs(t, append(baseArgs(t, dir), "--mode", "full", "--experimental.validator"))
		code, last := runBin(t, args...)
		if code != 1 || !strings.HasPrefix(last, "fatal: open deposit store: ") {
			t.Fatalf("exit %d, %q; want exit 1 and an open deposit store error", code, last)
		}
	})

	t.Run("invalid JWT secret", func(t *testing.T) {
		dir := t.TempDir()
		jwt := filepath.Join(dir, "jwt.hex")
		os.WriteFile(jwt, []byte("0x1234"), 0o600)
		args := upstreamArgs(t, append(baseArgs(t, dir), "--authrpc.jwtsecret", jwt))
		code, last := runBin(t, args...)
		if want := "fatal: invalid JWT secret in " + jwt + " (want 32 hex-encoded bytes)"; code != 1 || last != want {
			t.Fatalf("exit %d, %q; want exit 1, %q", code, last, want)
		}
	})

	t.Run("JWT secret is a directory", func(t *testing.T) {
		dir := t.TempDir()
		args := upstreamArgs(t, append(baseArgs(t, dir), "--authrpc.jwtsecret", dir))
		code, last := runBin(t, args...)
		if want := "fatal: read " + dir + ": is a directory"; code != 1 || last != want {
			t.Fatalf("exit %d, %q; want exit 1, %q", code, last, want)
		}
	})

	t.Run("JWT path below a file", func(t *testing.T) {
		dir := t.TempDir()
		file := filepath.Join(dir, "file")
		os.WriteFile(file, nil, 0o644)
		jwt := filepath.Join(file, "jwt.hex")
		args := upstreamArgs(t, append(baseArgs(t, dir), "--authrpc.jwtsecret", jwt))
		code, last := runBin(t, args...)
		if want := "fatal: open " + jwt + ": not a directory"; code != 1 || last != want {
			t.Fatalf("exit %d, %q; want exit 1, %q", code, last, want)
		}
	})

	t.Run("JWT secret cannot be generated", func(t *testing.T) {
		// Links to missing paths fail for root too, unlike permissions.
		dir := t.TempDir()
		link := filepath.Join(dir, "link")
		jwt := filepath.Join(dir, "jwt.hex")
		for _, l := range []string{link, jwt} {
			if err := os.Symlink(filepath.Join(dir, "missing", "target"), l); err != nil {
				t.Fatal(err)
			}
		}
		for _, tc := range []struct{ jwt, want string }{
			{filepath.Join(link, "jwt.hex"), "fatal: mkdir " + link + ": file exists"},
			{jwt, "fatal: open " + jwt + ": no such file or directory"},
		} {
			args := upstreamArgs(t, append(baseArgs(t, filepath.Join(dir, "data")), "--authrpc.jwtsecret", tc.jwt))
			code, last := runBin(t, args...)
			if code != 1 || last != tc.want {
				t.Fatalf("exit %d, %q; want exit 1, %q", code, last, tc.want)
			}
		}
	})

	t.Run("RPC port in use", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		port := fmt.Sprint(ln.Addr().(*net.TCPAddr).Port)
		code, last := runBin(t, upstreamArgs(t, append(baseArgs(t, t.TempDir()), "--rpc.port", port, "--log.level", "error"))...)
		if code != 1 || !strings.Contains(last, "Listen failed") || !strings.Contains(last, "server=rpc") {
			t.Fatalf("exit %d, %q; want exit 1 and a listen failure for the rpc server", code, last)
		}
	})
}

// TestDiskHardLimitExits stops the node with status 2 when the first disk
// measurement is over the total limit.
func TestDiskHardLimitExits(t *testing.T) {
	dir := t.TempDir()
	args := upstreamArgs(t, append(baseArgs(t, dir), "--disk.total-limit", "1B", "--log.level", "error"))
	code, last := runBin(t, args...)
	if code != 2 || !strings.Contains(last, "Exiting") ||
		!strings.Contains(last, `err="disk hard limit exceeded: execution + consensus disk usage exceeds disk.total-limit"`) {
		t.Fatalf("exit %d, %q; want exit 2 and the disk hard limit error", code, last)
	}
	if _, err := os.Stat(filepath.Join(dir, "jwt", "jwt.hex")); err != nil {
		t.Fatalf("missing JWT secret was not generated: %v", err)
	}
}

var metricsAddr = regexp.MustCompile(`HTTP server started +server=metrics addr=(127\.0\.0\.1:\d+)`)

// serveUntilSignal starts the node, waits for the metrics server, returns
// its /health answer, then stops the node with SIGTERM and checks that it
// exits with status 0.
func serveUntilSignal(t *testing.T, args ...string) map[string]any {
	t.Helper()
	cmd := command(t, append(args, "--metrics.addr", "127.0.0.1:0", "--log.level", "info")...)
	logFile := filepath.Join(t.TempDir(), "stderr")
	f, err := os.Create(logFile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var addr string
	for deadline := time.Now().Add(30 * time.Second); addr == "" && time.Now().Before(deadline); {
		data, _ := os.ReadFile(logFile)
		if m := metricsAddr.FindSubmatch(data); m != nil {
			addr = string(m[1])
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if addr == "" {
		cmd.Process.Kill()
		cmd.Wait()
		data, _ := os.ReadFile(logFile)
		t.Fatalf("metrics server did not start:\n%s", data)
	}
	resp, err := http.Get("http://" + addr + "/health")
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatal(err)
	}
	var health map[string]any
	json.NewDecoder(resp.Body).Decode(&health)
	resp.Body.Close()
	cmd.Process.Signal(syscall.SIGTERM)
	if err := cmd.Wait(); err != nil {
		data, _ := os.ReadFile(logFile)
		t.Fatalf("exit after SIGTERM: %v\n%s", err, data)
	}
	data, _ := os.ReadFile(logFile)
	if !strings.Contains(string(data), "Shutting down") || !strings.Contains(string(data), "signal=terminated") {
		t.Fatalf("no shutdown line after SIGTERM:\n%s", data)
	}
	return health
}

// TestServesUntilSignalWithUpstreams runs in rpc mode on opt-in upstreams
// with an existing JWT secret, reports the upstreams as the source on
// /health, and exits cleanly on SIGTERM.
func TestServesUntilSignalWithUpstreams(t *testing.T) {
	dir := t.TempDir()
	jwt := filepath.Join(dir, "jwt.hex")
	os.WriteFile(jwt, []byte("0x"+strings.Repeat("ab", 32)+"\n"), 0o600)
	args := append(baseArgs(t, dir), "--authrpc.jwtsecret", jwt, "--exec.prefetch-parallel", "4")
	health := serveUntilSignal(t, upstreamArgs(t, args)...)
	if health["mode"] != "rpc" || health["source"] != "rpc-upstreams" || health["cacheCap"] != float64(1<<30) {
		t.Fatalf("health %v; want mode rpc, source rpc-upstreams, cacheCap %d", health, 1<<30)
	}
	if _, ok := health["deposits"]; ok {
		t.Fatalf("health %v reports deposits in rpc mode", health)
	}
}

// loopbackBootnode returns a bootnode URL on loopback where nothing listens,
// so the node never contacts the public network.
func loopbackBootnode(t *testing.T) string {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return enode.NewV4(&key.PublicKey, net.IPv4(127, 0, 0, 1), 1, 1).URLv4()
}

// TestServesUntilSignalOnP2P runs in full mode on the p2p network (a
// loopback bootnode only, no NAT), reports peers and deposit progress on
// /health, and exits cleanly on SIGTERM.
func TestServesUntilSignalOnP2P(t *testing.T) {
	args := append(baseArgs(t, t.TempDir()), "--mode", "full", "--experimental.validator",
		"--p2p.bootnodes", loopbackBootnode(t), "--p2p.nat", "none", "--p2p.port", "0")
	health := serveUntilSignal(t, args...)
	if health["mode"] != "full" || health["cacheCap"] != float64(4<<30) {
		t.Fatalf("health %v; want mode full, cacheCap %d", health, 4<<30)
	}
	if p2p, ok := health["p2p"].(map[string]any); !ok || p2p["eth"] != float64(0) || p2p["snap"] != float64(0) {
		t.Fatalf("health p2p %v; want 0 eth and 0 snap peers", health["p2p"])
	}
	if dep, ok := health["deposits"].(map[string]any); !ok || dep["done"] != false || dep["logs"] != float64(0) {
		t.Fatalf("health deposits %v; want an unfinished scan with 0 logs", health["deposits"])
	}
}

func TestStopWithin(t *testing.T) {
	start := time.Now()
	stopWithin(50*time.Millisecond, "stuck", func() { select {} })
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("waited %s for a stuck part", d)
	}
	stopped := false
	stopWithin(time.Minute, "quick", func() { stopped = true })
	if !stopped {
		t.Fatal("did not wait for the part to stop")
	}
}
