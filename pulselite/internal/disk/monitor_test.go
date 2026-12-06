package disk

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pulsechainlite/pulselite/internal/metrics"
)

func writeFile(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestUsageCountsRegularFiles(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a"), 100)
	writeFile(t, filepath.Join(dir, "sub", "deeper", "b"), 250)
	if err := os.Symlink(filepath.Join(dir, "a"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if got := Usage(dir); got != 350 {
		t.Fatalf("Usage = %d, want 350 (symlinks not counted)", got)
	}
	if got := Usage(filepath.Join(dir, "missing")); got != 0 {
		t.Fatalf("Usage of a missing directory = %d, want 0", got)
	}
}

func TestMeasureUpdatesMetrics(t *testing.T) {
	exec, w1, w2 := t.TempDir(), t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(exec, "db"), 1000)
	writeFile(t, filepath.Join(w1, "beacon"), 300)
	writeFile(t, filepath.Join(w2, "logs"), 20)
	m := &Monitor{ExecDir: exec, Watch: []string{w1, w2}}
	s := m.Measure()
	if s != (Sample{Execution: 1000, Watched: 320}) {
		t.Fatalf("sample = %+v", s)
	}
	if metrics.DiskExecution.Value() != 1000 || metrics.DiskWatched.Value() != 320 || metrics.DiskTotal.Value() != 1320 {
		t.Fatalf("gauges = %v %v %v", metrics.DiskExecution.Value(), metrics.DiskWatched.Value(), metrics.DiskTotal.Value())
	}
}

func TestLimits(t *testing.T) {
	cases := []struct {
		name string
		m    Monitor
		s    Sample
		soft bool
		hard string
	}{
		{"below limits", Monitor{ExecLimit: 1000, TotalLimit: 2000, FailHard: true}, Sample{Execution: 800, Watched: 100}, false, ""},
		{"soft limit", Monitor{ExecLimit: 1000, FailHard: true}, Sample{Execution: 801}, true, ""},
		{"exec hard limit", Monitor{ExecLimit: 1000, FailHard: true}, Sample{Execution: 1001}, true,
			"execution data directory exceeds disk.limit"},
		{"total hard limit", Monitor{TotalLimit: 1000, FailHard: true}, Sample{Execution: 600, Watched: 401}, false,
			"execution + consensus disk usage exceeds disk.total-limit"},
		{"both hard limits", Monitor{ExecLimit: 1000, TotalLimit: 1500, FailHard: true}, Sample{Execution: 1200, Watched: 400}, true,
			"execution + consensus disk usage exceeds disk.total-limit"},
		{"hard limit without fail-hard", Monitor{ExecLimit: 1000}, Sample{Execution: 2000}, true, ""},
		{"no limits", Monitor{FailHard: true}, Sample{Execution: 1 << 40}, false, ""},
	}
	for _, c := range cases {
		m := c.m
		soft, hard := false, ""
		m.OnSoftLimit = func() { soft = true }
		m.OnHardLimit = func(reason string) { hard = reason }
		m.check(c.s)
		if soft != c.soft || hard != c.hard {
			t.Errorf("%s: soft %v hard %q, want %v %q", c.name, soft, hard, c.soft, c.hard)
		}
	}
	// Callbacks are optional.
	(&Monitor{ExecLimit: 1, TotalLimit: 1, FailHard: true}).check(Sample{Execution: 5})
}

func TestRunMeasuresUntilCancelled(t *testing.T) {
	exec := t.TempDir()
	writeFile(t, filepath.Join(exec, "db"), 900)
	ctx, cancel := context.WithCancel(context.Background())
	softs := make(chan struct{}, 16)
	m := &Monitor{ExecDir: exec, Interval: 5 * time.Millisecond, ExecLimit: 1000,
		OnSoftLimit: func() { softs <- struct{}{} }}
	done := make(chan struct{})
	go func() {
		m.Run(ctx)
		close(done)
	}()
	for i := 0; i < 2; i++ { // the first sample and one tick
		select {
		case <-softs:
		case <-time.After(5 * time.Second):
			t.Fatal("no measurement")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestGB(t *testing.T) {
	if got := gb(1_234_567_890); got != "1.235GB" {
		t.Fatalf("gb = %q", got)
	}
	if got := gb(0); got != "0.000GB" {
		t.Fatalf("gb = %q", got)
	}
}
