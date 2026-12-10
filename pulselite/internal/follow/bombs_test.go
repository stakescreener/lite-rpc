package follow

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/metrics"
	"strings"
	"testing"
	"time"
)

const mib = 1 << 20

// peakHeap runs fn and returns the peak growth of the live heap meanwhile
// (sampled every millisecond) and the time it took.
func peakHeap(fn func()) (uint64, time.Duration) {
	runtime.GC()
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(sample)
	base, peak := sample[0].Value.Uint64(), uint64(0)
	done, sampled := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			metrics.Read(sample)
			if v := sample[0].Value.Uint64(); v > base && v-base > peak {
				peak = v - base
			}
			select {
			case <-done:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	start := time.Now()
	fn()
	took := time.Since(start)
	close(done)
	<-sampled
	return peak, took
}

// beaconBomb serves head, n bytes of fill and tail on every beacon path, or
// with slow, one byte every 20 ms until the client leaves.
func beaconBomb(t *testing.T, head string, fill byte, n int, tail string, slow bool) *BeaconClient {
	t.Helper()
	chunk := bytes.Repeat([]byte{fill}, 64<<10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, head)
		for left := n; left > 0 || slow; left -= len(chunk) {
			part := chunk[:min(max(left, 1), len(chunk))]
			if slow {
				part = chunk[:1]
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-time.After(20 * time.Millisecond):
				}
			}
			if _, err := w.Write(part); err != nil {
				return
			}
		}
		io.WriteString(w, tail)
	}))
	t.Cleanup(srv.Close)
	return NewBeaconClient(srv.URL)
}

func TestBombBeaconReplies(t *testing.T) {
	calls := map[string]func(c *BeaconClient, ctx context.Context) error{
		"blinded block": func(c *BeaconClient, ctx context.Context) error {
			_, err := c.ExecutionPayload(ctx, "head")
			return err
		},
		"syncing":    func(c *BeaconClient, ctx context.Context) error { _, err := c.Syncing(ctx); return err },
		"peer count": func(c *BeaconClient, ctx context.Context) error { _, err := c.PeerCount(ctx); return err },
	}
	for name, call := range calls {
		for _, b := range []struct {
			what    string
			c       *BeaconClient
			maxPeak uint64
			maxTime time.Duration
		}{
			// The decoder doubles its buffer up to the 64 MiB limit.
			{"512 MiB string", beaconBomb(t, `{"data":{"message":{"slot":"`, 'a', 512*mib, `"}}}`, false), 320 * mib, 10 * time.Second},
			{"100,000 nested arrays", beaconBomb(t, `{"data":`, '[', 100_000, "", false), mib, time.Second},
			{"endless slow body", beaconBomb(t, `{"data":{"slot":"`, 'a', 0, "", true), mib, time.Second},
		} {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			if b.what == "512 MiB string" {
				ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
			}
			var err error
			peak, took := peakHeap(func() { err = call(b.c, ctx) })
			cancel()
			t.Logf("%s, %s: %v, %d MiB peak, %v", name, b.what, err, peak/mib, took)
			if err == nil || peak > b.maxPeak || took > b.maxTime {
				t.Errorf("%s, %s: %v, %d MiB peak in %v; want an error, at most %d MiB and %v",
					name, b.what, firstLine(err), peak/mib, took, b.maxPeak/mib, b.maxTime)
			}
		}
	}
}

func firstLine(err error) string {
	if err == nil {
		return "<nil>"
	}
	s, _, _ := strings.Cut(err.Error(), "\n")
	return s[:min(len(s), 200)]
}
