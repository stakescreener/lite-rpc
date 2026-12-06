package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// replyServer answers every POST with status and body and records the last
// request body.
func replyServer(t *testing.T, status int, body string, delay time.Duration) (*httptest.Server, *atomic.Value, *atomic.Int32) {
	t.Helper()
	var last atomic.Value
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		b, _ := io.ReadAll(r.Body)
		last.Store(string(b))
		time.Sleep(delay)
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &last, &calls
}

func proxyPool(t *testing.T, urls ...string) *Pool {
	t.Helper()
	p, err := NewPool(urls)
	if err != nil {
		t.Fatal(err)
	}
	p.Timeout = 300 * time.Millisecond
	return p
}

func TestProxyFailsOver(t *testing.T) {
	answer := `[{"jsonrpc":"2.0","id":1,"result":"0x1"},{"jsonrpc":"2.0","id":2,"result":"0x2"}]`
	down, _, _ := replyServer(t, http.StatusServiceUnavailable, "unavailable", 0)
	slow, _, _ := replyServer(t, http.StatusOK, answer, time.Second)
	up, got, _ := replyServer(t, http.StatusOK, answer, 0)
	p := proxyPool(t, down.URL, slow.URL, up.URL)
	batch := `[{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber"},{"jsonrpc":"2.0","id":2,"method":"eth_chainId"}]`
	// Endpoint order rotates: run enough times to start at each endpoint.
	for i := 0; i < 3; i++ {
		out, err := p.Proxy(context.Background(), []byte(batch))
		if err != nil || string(out) != answer {
			t.Fatalf("run %d: proxy = %s, %v; want the answer", i, out, err)
		}
	}
	if got.Load() != batch {
		t.Fatalf("upstream got %v, want the batch as sent", got.Load())
	}
}

// A JSON-RPC error is the upstream's answer, not a failure.
func TestProxyPassesRPCErrors(t *testing.T) {
	revert := `{"jsonrpc":"2.0","id":1,"error":{"code":3,"message":"execution reverted: boom","data":"0x08c379a0"}}`
	a, _, aCalls := replyServer(t, http.StatusOK, revert, 0)
	b, _, bCalls := replyServer(t, http.StatusOK, revert, 0)
	p := proxyPool(t, a.URL, b.URL)
	out, err := p.Proxy(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[]}`))
	if err != nil || string(out) != revert {
		t.Fatalf("proxy = %s, %v; want the revert as answered", out, err)
	}
	if aCalls.Load()+bCalls.Load() != 1 {
		t.Fatalf("%d upstream calls, want 1", aCalls.Load()+bCalls.Load())
	}
}

func TestProxyScrubsEndpointSecrets(t *testing.T) {
	const key = "s3cretApiKey123"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"invalid key `+key+` for path `+r.URL.Path+`"}}`)
	}))
	defer srv.Close()
	p := proxyPool(t, srv.URL+"/v1/"+key)
	out, err := p.Proxy(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), key) || !strings.Contains(string(out), redactedMark) {
		t.Fatalf("answer %s still contains the key", out)
	}
}

func TestProxyHandler(t *testing.T) {
	down, _, _ := replyServer(t, http.StatusBadGateway, "", 0)
	h := proxyPool(t, down.URL).ProxyHandler()

	serve := func(method, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, "/", bytes.NewBufferString(body)))
		return rec
	}
	if rec := serve(http.MethodGet, ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET status %d, want 405", rec.Code)
	}

	var batch []errorReply
	if err := json.Unmarshal(serve(http.MethodPost, `[{"id":1,"method":"a"},{"id":"x","method":"b"}]`).Body.Bytes(), &batch); err != nil {
		t.Fatal(err)
	}
	if len(batch) != 2 || string(batch[0].ID) != "1" || string(batch[1].ID) != `"x"` ||
		!strings.HasPrefix(batch[0].Error.Message, "upstream unavailable: ") {
		t.Fatalf("batch replies %+v: want one error per request, with its id", batch)
	}
	var one errorReply
	if err := json.Unmarshal(serve(http.MethodPost, `{"id":7,"method":"a"}`).Body.Bytes(), &one); err != nil {
		t.Fatal(err)
	}
	if string(one.ID) != "7" || one.Error.Code != -32000 {
		t.Fatalf("reply %+v: want error -32000 for id 7", one)
	}
}

func TestCanProxy(t *testing.T) {
	pool := func(urls ...string) *Pool {
		p := &Pool{}
		for _, u := range urls {
			p.eps = append(p.eps, &Endpoint{URL: u})
		}
		return p
	}
	if !pool("ws://a.example", "https://b.example/key").CanProxy() {
		t.Error("https endpoint not proxied")
	}
	if pool("ws://a.example", "/tmp/geth.ipc").CanProxy() {
		t.Error("websocket or IPC endpoint proxied")
	}
}
