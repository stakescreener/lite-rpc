package upstream

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/rpc"
)

// rawStatus answers every request with the given status line text.
func rawStatus(t *testing.T, status func(r *http.Request) string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprintf(conn, "HTTP/1.1 %s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", status(r))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestHTTPStatusTextNotShown calls upstreams that put the key in the text of
// the status line. The error names the code, with Go's own text for it.
func TestHTTPStatusTextNotShown(t *testing.T) {
	for _, tc := range []struct {
		status, want string
	}{
		{"403 bad key " + testKey, "http status 403 Forbidden"},
		{"599 bad key " + testKey, "http status 599"},
	} {
		srv := rawStatus(t, func(*http.Request) string { return tc.status })
		p, err := NewPool([]string{srv.URL + "/v2/" + testKey})
		if err != nil {
			t.Fatal(err)
		}
		var res any
		err = p.Call(context.Background(), &res, false, "eth_blockNumber")
		assertNoKey(t, tc.want, err)
		if !strings.HasSuffix(err.Error(), ": "+tc.want) {
			t.Errorf("error %q, want it to end in %q", err, tc.want)
		}
	}
}

// The password has characters that a URL escapes. HTTP encodes it decoded,
// and the websocket client encodes it as it is in the URL.
const (
	authUserinfo = "user:p%40ss%2Fword-" + testKey
	authDecoded  = "user:p@ss/word-" + testKey
)

// assertNoAuth fails if text has any base64 form of the userinfo.
func assertNoAuth(t *testing.T, what, text string) {
	t.Helper()
	for _, s := range []string{authUserinfo, authDecoded} {
		for _, enc := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
			if strings.Contains(text, enc.EncodeToString([]byte(s))) {
				t.Errorf("%s: %q leaks the credentials", what, text)
				return
			}
		}
	}
}

// TestBasicAuthEchoNotShown calls an upstream that repeats the Authorization
// header in the message or the data of a JSON-RPC error.
func TestBasicAuthEchoNotShown(t *testing.T) {
	for _, field := range []string{"message", "data"} {
		t.Run(field, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth := r.Header.Get("Authorization")
				if auth != "Basic "+base64.StdEncoding.EncodeToString([]byte(authDecoded)) {
					t.Errorf("Authorization = %q, want the decoded userinfo", auth)
				}
				var req struct {
					ID json.RawMessage `json:"id"`
				}
				json.NewDecoder(r.Body).Decode(&req)
				rpcErr := map[string]any{"code": -32000, "message": "denied"}
				rpcErr[field] = "denied for " + auth
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": rpcErr})
			}))
			defer srv.Close()
			p, err := NewPool([]string{strings.Replace(srv.URL, "://", "://"+authUserinfo+"@", 1)})
			if err != nil {
				t.Fatal(err)
			}
			var res any
			err = p.Call(context.Background(), &res, false, "eth_call")
			if err == nil {
				t.Fatal("no error")
			}
			assertNoAuth(t, "error", err.Error())
			var de rpc.DataError
			if errors.As(err, &de) {
				assertNoAuth(t, "error data", fmt.Sprint(de.ErrorData()))
			}
			var re rpc.Error
			if !errors.As(err, &re) || re.ErrorCode() != -32000 {
				t.Errorf("error %v lost the JSON-RPC code", err)
			}
		})
	}
}

// TestWebsocketAuthEchoNotShown dials an upstream that refuses the websocket
// handshake and repeats the Authorization header in the status text.
func TestWebsocketAuthEchoNotShown(t *testing.T) {
	srv := rawStatus(t, func(r *http.Request) string {
		auth := r.Header.Get("Authorization")
		if auth != "Basic "+base64.StdEncoding.EncodeToString([]byte(authUserinfo)) {
			t.Errorf("Authorization = %q, want the escaped userinfo", auth)
		}
		return "403 denied for " + auth
	})
	_, err := NewPool([]string{strings.Replace(srv.URL, "http://", "ws://"+authUserinfo+"@", 1)})
	if err == nil {
		t.Fatal("no error for a refused handshake")
	}
	assertNoAuth(t, "dial error", err.Error())
}

// TestSanitizeBasicAuthForms covers the base64 variants, and a URL with a key
// as the user name and no password.
func TestSanitizeBasicAuthForms(t *testing.T) {
	for _, tc := range []struct {
		userinfo string
		plain    []string
	}{
		{authUserinfo, []string{authUserinfo, authDecoded}},
		{testKey, []string{testKey, testKey + ":"}},
		{"u:~~~%3F%3F%3F%3E%3E%3E", []string{"u:~~~???>>>"}}, // base64 with + and /
	} {
		raw := "https://" + tc.userinfo + "@rpc.example.com"
		for _, plain := range tc.plain {
			for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
				token := enc.EncodeToString([]byte(plain))
				got := sanitize(raw, "rpc.example.com", errors.New("denied for Basic "+token)).Error()
				if strings.Contains(got, strings.TrimRight(token, "=")) {
					t.Errorf("userinfo %q: error %q leaks %q", tc.userinfo, got, token)
				}
			}
		}
	}
}
