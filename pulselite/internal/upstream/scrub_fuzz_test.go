package upstream

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// FuzzScrubBody: whatever the upstream answers, a proxied reply never shows
// the endpoint's secret to the client, in any encoding the client can undo.
func FuzzScrubBody(f *testing.F) {
	for _, s := range redactSeeds {
		f.Add(s.secret, s.where, s.form, s.reply)
	}
	f.Fuzz(func(t *testing.T, secret string, where, form uint8, reply string) {
		raw, ok := secretURL(secret, where)
		if !ok {
			return
		}
		msg := strings.ReplaceAll(reply, "%s", echo(raw, secret, form))
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "error": map[string]any{"code": -32000, "message": msg}})
		// The upstream's own encoder may escape differently: also try the
		// echo written into the JSON text as it is.
		for _, b := range [][]byte{body, []byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"` + msg + `"}}`)} {
			if !json.Valid(b) {
				continue // Proxy rejects it before scrubbing
			}
			if out := scrubBody(raw, b); shows(string(out), secret, false) {
				t.Fatalf("reply %s for %s shows the secret %q", out, raw, secret)
			}
		}
	})
}

// FuzzRedactAll: a redacted endpoint list shows only scheme://host for each
// endpoint, whatever the URLs hold.
func FuzzRedactAll(f *testing.F) {
	for _, s := range redactSeeds {
		f.Add(s.secret, s.where, "wss://ws.example.org/key/"+s.secret)
	}
	f.Add("x", uint8(0), "not a url")
	f.Add("x", uint8(0), "https://user:pa@ss@host.example/k?x=1#frag")
	f.Fuzz(func(t *testing.T, secret string, where uint8, other string) {
		raw, ok := secretURL(secret, where)
		if !ok {
			raw = "https://rpc.example.org"
		}
		got := RedactAll([]string{raw, other})
		parts := strings.Split(got, ",")
		if len(parts) < 2 || parts[0] != "https://rpc.example.org" {
			t.Fatalf("RedactAll(%q, %q) = %q, want https://rpc.example.org first", raw, other, got)
		}
		r := Redact(other)
		if got != parts[0]+","+r {
			t.Fatalf("RedactAll = %q, want the Redact of each joined with commas", got)
		}
		if ok && shows(parts[0], secret, true) { // other's host is shown by design
			t.Fatalf("RedactAll(%q) = %q shows the secret", raw, got)
		}
		// The second endpoint: only its scheme and host, or the mark.
		if u, err := url.Parse(other); r != "<redacted>" && (err != nil || r != u.Scheme+"://"+u.Host) {
			t.Fatalf("Redact(%q) = %q, want scheme://host", other, r)
		}
		if u, err := url.Parse(other); err == nil && u.User != nil && u.User.String() != "" && strings.Contains(r, u.User.String()+"@") {
			t.Fatalf("Redact(%q) = %q keeps the userinfo", other, r)
		}
	})
}

// An upstream written in Go echoes the basic auth password in an error; its
// JSON encoder writes & as &. The client must not see the password.
func TestProxyHidesJSONEscapedSecret(t *testing.T) {
	const pw = "p&ssw0rd&more"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, got, _ := r.BasicAuth()
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1,
			"error": map[string]any{"code": -32000, "message": "bad password " + got}})
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	u.User = url.UserPassword("rpcuser", pw)
	p := proxyPool(t, u.String())
	out, err := p.Proxy(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId"}`))
	if err != nil {
		t.Fatal(err)
	}
	if shows(string(out), pw, false) {
		t.Fatalf("answer %s shows the password", out)
	}
	var reply errorReply
	if json.Unmarshal(out, &reply) != nil || string(reply.ID) != "1" || reply.Error.Code == 0 {
		t.Fatalf("answer %s: want an error reply for id 1", out)
	}
}
