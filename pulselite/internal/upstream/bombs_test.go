package upstream

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/metrics"
	"strings"
	"testing"
	"time"
)

// measure runs fn and returns the peak growth of the live heap meanwhile
// (sampled every millisecond, all goroutines) and the time it took.
func measure(fn func()) (uint64, time.Duration) {
	runtime.GC()
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(sample)
	base, peak := sample[0].Value.Uint64(), uint64(0)
	done := make(chan struct{})
	sampled := make(chan struct{})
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

const mib = 1 << 20

// streamServer answers every request with head, then n bytes of fill, then
// tail, written from one buffer.
func streamServer(t *testing.T, status int, header http.Header, head string, fill byte, n int, tail string) *httptest.Server {
	t.Helper()
	chunk := bytes.Repeat([]byte{fill}, 64<<10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		for k, v := range header {
			w.Header()[k] = v
		}
		w.WriteHeader(status)
		io.WriteString(w, head)
		for left := n; left > 0; left -= len(chunk) {
			if _, err := w.Write(chunk[:min(left, len(chunk))]); err != nil {
				return
			}
		}
		io.WriteString(w, tail)
	}))
	t.Cleanup(srv.Close)
	return srv
}

const call = `{"jsonrpc":"2.0","id":1,"method":"eth_chainId"}`

func TestBombProxyHugeReply(t *testing.T) {
	srv := streamServer(t, http.StatusOK, nil, `{"jsonrpc":"2.0","id":1,"result":"`, 'a', 256*mib, `"}`)
	p := proxyPool(t, srv.URL)
	p.Timeout = 20 * time.Second
	var err error
	alloc, took := measure(func() { _, err = p.Proxy(context.Background(), []byte(call)) })
	t.Logf("256 MiB reply: %v, %d MiB peak heap, %v", err, alloc/mib, took)
	if err == nil || !strings.Contains(err.Error(), "response too large") || alloc > 4*MaxProxyBody || took > slow*10*time.Second {
		t.Fatalf("256 MiB reply: %v, %d MiB peak heap in %v; want too large, at most 256 MiB", err, alloc/mib, took)
	}
}

func TestBombProxyDeepNesting(t *testing.T) {
	srv := streamServer(t, http.StatusOK, nil, "", '[', 100_000, strings.Repeat("]", 100_000))
	p := proxyPool(t, srv.URL)
	var err error
	alloc, took := measure(func() { _, err = p.Proxy(context.Background(), []byte(call)) })
	t.Logf("100,000 nested arrays: %v, %d KiB peak heap, %v", err, alloc>>10, took)
	if err == nil || alloc > 16*mib || took > time.Second {
		t.Fatalf("nested reply: %v, %d bytes in %v; want rejected, under 16 MiB and 1 s", err, alloc, took)
	}
}

// Go's transport asks for gzip itself and decompresses before the body
// reaches Proxy, so MaxProxyBody limits the decompressed size.
func TestBombProxyGzip(t *testing.T) {
	var gz bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&gz, gzip.BestCompression)
	zeros := make([]byte, mib)
	for i := 0; i < 1024; i++ { // 1 GiB of zeros
		zw.Write(zeros)
	}
	zw.Close()
	var asked string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.Header.Get("Accept-Encoding")
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(gz.Bytes())
	}))
	defer srv.Close()
	p := proxyPool(t, srv.URL)
	p.Timeout = 20 * time.Second
	var err error
	alloc, took := measure(func() { _, err = p.Proxy(context.Background(), []byte(call)) })
	t.Logf("gzip bomb (%d KiB to 1 GiB, Accept-Encoding %q): %v, %d MiB peak heap, %v", gz.Len()>>10, asked, err, alloc/mib, took)
	if asked != "gzip" || err == nil || !strings.Contains(err.Error(), "response too large") || alloc > 4*MaxProxyBody || took > slow*10*time.Second {
		t.Fatalf("gzip bomb: %v, %d MiB in %v; want too large, at most 256 MiB", err, alloc/mib, took)
	}
}

func TestBombProxySlowBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for {
			if _, err := io.WriteString(w, " "); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}))
	defer srv.Close()
	p := proxyPool(t, srv.URL) // 300 ms timeout
	var err error
	_, took := measure(func() { _, err = p.Proxy(context.Background(), []byte(call)) })
	t.Logf("endless slow body: %v after %v", err, took)
	if err == nil || took > time.Second {
		t.Fatalf("endless body: %v after %v; want a timeout within 1 s", err, took)
	}
}

// The rpc client (Call, Batch) reads upstream answers whole. A huge answer
// must fail without holding much more than MaxProxyBody.
func TestBombCallHugeReply(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
	}{{"200", http.StatusOK}, {"500", http.StatusInternalServerError}} {
		srv := streamServer(t, c.status, nil, `{"jsonrpc":"2.0","id":1,"result":"`, 'a', 512*mib, `"}`)
		p, err := NewPool([]string{srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		p.Timeout = 30 * time.Second
		var out json.RawMessage
		alloc, took := measure(func() { err = p.Call(context.Background(), &out, false, "eth_chainId") })
		t.Logf("%s with a 512 MiB body: %v, %d MiB peak heap, %v", c.name, err, alloc/mib, took)
		// json.Decoder doubles its buffer: up to 5 times the limit.
		if err == nil || alloc > 5*MaxProxyBody || took > slow*20*time.Second {
			t.Fatalf("%s with a 512 MiB body: %v, %d MiB peak heap in %v; want an error, at most 320 MiB", c.name, err, alloc/mib, took)
		}
	}
}

func TestBombClientRequests(t *testing.T) {
	down := streamServer(t, http.StatusBadGateway, nil, "", ' ', 0, "")
	h := proxyPool(t, down.URL).ProxyHandler()
	serve := func(body []byte) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)))
		return rec
	}
	var batch bytes.Buffer
	batch.WriteByte('[')
	for i := 0; i < 100_000; i++ {
		if i > 0 {
			batch.WriteByte(',')
		}
		fmt.Fprintf(&batch, `{"jsonrpc":"2.0","id":%d,"method":"eth_chainId"}`, i)
	}
	batch.WriteByte(']')
	huge := append(append([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":["`), bytes.Repeat([]byte{'a'}, 60*mib)...), `"]}`...)
	for _, c := range []struct {
		name    string
		body    []byte
		replies int // error replies wanted; 0 for a 413
		maxMiB  uint64
	}{
		{"100,000-item batch", batch.Bytes(), 100_000, 256},
		{"100,000 nested arrays", []byte(strings.Repeat("[", 100_000)), 1, 16},
		// Bounded by MaxProxyBody: io.ReadAll's growth and one copy.
		{"60 MiB param", huge, 1, 320},
		{"65 MiB body", bytes.Repeat([]byte{' '}, 65*mib), 0, 320},
	} {
		var rec *httptest.ResponseRecorder
		alloc, took := measure(func() { rec = serve(c.body) })
		t.Logf("%s (%d KiB): status %d, %d KiB answer, %d MiB peak heap, %v", c.name, len(c.body)>>10, rec.Code, rec.Body.Len()>>10, alloc/mib, took)
		if alloc > c.maxMiB*mib || took > slow*5*time.Second {
			t.Fatalf("%s: %d MiB peak heap in %v; want at most %d MiB and 5 s", c.name, alloc/mib, took, c.maxMiB)
		}
		if c.replies == 0 {
			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("%s: status %d, want 413", c.name, rec.Code)
			}
			continue
		}
		var replies []errorReply
		if c.replies == 1 {
			replies = make([]errorReply, 1)
			json.Unmarshal(rec.Body.Bytes(), &replies[0])
		} else {
			json.Unmarshal(rec.Body.Bytes(), &replies)
		}
		if len(replies) != c.replies || replies[len(replies)-1].Error.Code != -32000 {
			t.Fatalf("%s: %d replies, want %d errors", c.name, len(replies), c.replies)
		}
	}
}
