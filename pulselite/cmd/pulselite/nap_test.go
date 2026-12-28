package main

import (
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestSleepAfter runs the real program: it goes to sleep when nobody uses it,
// tells the consensus client with the marker file, answers eth_chainId without
// waking up, wakes up, and exits cleanly on SIGTERM.
func TestSleepAfter(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	_, port, _ := net.SplitHostPort(addr)
	watch := t.TempDir()
	marker := filepath.Join(watch, "asleep")
	os.WriteFile(marker, nil, 0o644) // left over from an earlier run
	cmd := command(t, append(baseArgs(t, t.TempDir()), "--rpc.port", port, "--sleep-after", "3s", "--disk.watch", watch,
		"--p2p.bootnodes", loopbackBootnode(t), "--p2p.nat", "none", "--p2p.port", "0")...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()

	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("not %s", what)
			}
		}
	}
	state := func() string {
		res, err := http.Get("http://" + addr + "/ready")
		if err != nil {
			return ""
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	marked := func() bool { _, err := os.Stat(marker); return err == nil }
	asleep := func() bool { return strings.Contains(state(), `"state":"asleep"`) }
	awake := func() bool { s := state(); return s != "" && !strings.Contains(s, `"state":"asleep"`) }

	wait("awake, without the old marker", func() bool { return awake() && !marked() })
	wait("asleep", asleep)
	if !marked() {
		t.Fatal("consensus client not told to sleep")
	}
	res, err := http.Post("http://"+addr, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(b), `"0x171"`) || !asleep() {
		t.Fatalf("eth_chainId while asleep: %s", b)
	}
	if res, err := http.Post("http://"+addr+"/wake", "", nil); err != nil || res.StatusCode != http.StatusNoContent {
		t.Fatal(res, err)
	}
	wait("awake again", func() bool { return awake() && !marked() })
	cmd.Process.Signal(syscall.SIGTERM)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
}
