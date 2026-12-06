package deposits

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/log"
)

// logBuffer collects JSON log records written from any goroutine.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// records returns the decoded records with message msg.
func (b *logBuffer) records(t *testing.T, msg string) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(b.buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if rec["msg"] == msg {
			out = append(out, rec)
		}
	}
	return out
}

// captureLog sends the default logger's info records to a buffer until the
// test ends.
func captureLog(t *testing.T) *logBuffer {
	b := new(logBuffer)
	old := log.Root()
	log.SetDefault(log.NewLogger(log.JSONHandlerWithLevel(b, log.LevelInfo)))
	t.Cleanup(func() { log.SetDefault(old) })
	return b
}

// TestWalkLogsProgressAfterThirtySeconds logs the scan position once when
// a batch takes longer than 30 seconds, and not again for the fast batches
// after it.
func TestWalkLogsProgressAfterThirtySeconds(t *testing.T) {
	if testing.Short() {
		t.Skip("waits 31 seconds for the progress log")
	}
	DeployBlock = 1
	f, ch, _, expect := setup(t)
	src := newScripted(f)
	src.headers = func(from, count uint64, call int, hs []*types.Header) ([]*types.Header, error) {
		if from == 40 && call == 1 {
			time.Sleep(31 * time.Second)
		}
		return hs, nil
	}
	s := New(src, ch, memorydb.New())
	s.Batch, s.Parallel = 8, 1
	logs := captureLog(t)
	if err := s.step(context.Background(), ch.Finalized()); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, s, 1, 40, true, uint64(len(expect)))

	recs := logs.records(t, "Deposit history scan")
	if len(recs) != 1 {
		t.Fatalf("logged progress %d times, want once", len(recs))
	}
	// Blocks 40..33 are scanned; block 36 holds the only deposit log in them.
	want := map[string]any{"at": 32.0, "low": 33.0, "top": 40.0, "logs": 1.0}
	for k, v := range want {
		if recs[0][k] != v {
			t.Errorf("progress %s = %v, want %v", k, recs[0][k], v)
		}
	}
}
