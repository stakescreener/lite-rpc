package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

var proxySeeds = []string{
	`{"jsonrpc":"2.0","id":1,"method":"eth_chainId"}`,
	`[{"jsonrpc":"2.0","id":1,"method":"eth_chainId"},{"jsonrpc":"2.0","id":"x","method":"eth_blockNumber"}]`,
	`[{"id":{"a":[1,2]}},{"method":"no id"},{"id":null}]`,
	`[{"id":1},5,"x"]`,
	`[1,2,3]`,
	`[]`,
	`[{"id":1,"Id":2}]`,
	`not json`,
	``,
	` [ {"id" : 7 } ] `,
}

// assertErrorReplies checks that out answers every request in body: one
// error reply for a call, an array with one reply per item for a batch, each
// with the request's id (null if it has none) and the message msg.
func assertErrorReplies(t *testing.T, body, out []byte, msg string) {
	t.Helper()
	if !json.Valid(out) {
		t.Fatalf("reply %q to %q is not JSON", out, body)
	}
	// The id as go-ethereum's server reads it (the key in any letter case).
	idOf := func(raw json.RawMessage) string {
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		if json.Unmarshal(raw, &req) != nil || req.ID == nil {
			return "null"
		}
		var b bytes.Buffer
		json.Compact(&b, req.ID)
		return b.String()
	}
	check := func(raw json.RawMessage, want string) {
		var r errorReply
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatalf("reply %s to %q: %v", raw, body, err)
		}
		if r.JSONRPC != "2.0" || r.Error.Code != -32000 || r.Error.Message != msg || string(r.ID) != want {
			t.Fatalf("reply %s to %q: want error -32000 %q with id %s", raw, body, msg, want)
		}
	}
	var batch []json.RawMessage
	if err := json.Unmarshal(body, &batch); err == nil && len(batch) > 0 {
		var replies []json.RawMessage
		if err := json.Unmarshal(out, &replies); err != nil || len(replies) != len(batch) {
			t.Fatalf("reply %s to batch %q: want %d replies", out, body, len(batch))
		}
		for i := range batch {
			check(replies[i], idOf(batch[i]))
		}
		return
	}
	check(out, idOf(body))
}

// FuzzErrorReplies: whatever the client sent, the error answer is JSON with
// one reply per request and the client's ids.
func FuzzErrorReplies(f *testing.F) {
	for _, s := range proxySeeds {
		f.Add(s, "upstream unavailable: timeout")
	}
	f.Fuzz(func(t *testing.T, body, msg string) {
		if !utf8.ValidString(msg) || !json.Valid([]byte(`"`+msg+`"`)) {
			msg = "upstream unavailable" // the message is ours, not the client's
		}
		assertErrorReplies(t, []byte(body), errorReplies([]byte(body), msg), msg)
	})
}

// FuzzProxyHandler: with any client body and any upstream answer, the
// handler answers with the upstream's JSON, or, if the upstream failed,
// with error replies for every request in the body.
func FuzzProxyHandler(f *testing.F) {
	for _, s := range proxySeeds {
		f.Add(s, uint8(0), `{"jsonrpc":"2.0","id":1,"result":"0x171"}`)
		f.Add(s, uint8(3), `upstream down`)
	}
	var status atomic.Int32
	var answer atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.WriteHeader(int(status.Load()))
		io.WriteString(w, answer.Load().(string))
	}))
	defer srv.Close()
	p, err := NewPool([]string{srv.URL})
	if err != nil {
		f.Fatal(err)
	}
	p.Timeout = time.Second
	h := p.ProxyHandler()
	// No 4xx but 408 and 429: their handling is under review.
	statuses := []int{http.StatusOK, http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable}
	f.Fuzz(func(t *testing.T, body string, code uint8, upstream string) {
		st := statuses[int(code)%len(statuses)]
		status.Store(int32(st))
		answer.Store(upstream)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body)).WithContext(context.Background()))
		out := rec.Body.Bytes()
		if st == http.StatusOK && json.Valid([]byte(upstream)) {
			if !bytes.Equal(out, []byte(upstream)) {
				t.Fatalf("answer %q, want the upstream's %q", out, upstream)
			}
			return
		}
		var reply errorReply
		var replies []errorReply
		if json.Unmarshal(out, &reply) != nil && (json.Unmarshal(out, &replies) != nil || len(replies) == 0) {
			t.Fatalf("answer %q to %q: want error replies", out, body)
		}
		msg := reply.Error.Message
		if len(replies) > 0 {
			msg = replies[0].Error.Message
		}
		assertErrorReplies(t, []byte(body), out, msg)
	})
}
