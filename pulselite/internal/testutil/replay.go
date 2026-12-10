package testutil

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// ReplayServer answers JSON-RPC requests, single or batched, with replies
// saved from real upstreams. route names the file in dir that answers a
// request ("" for none); the saved reply gets the request's id. A request
// with no file gets a "method not found" error.
func ReplayServer(t testing.TB, dir string, route func(method string, params []json.RawMessage) string) *httptest.Server {
	t.Helper()
	type request struct {
		ID     json.RawMessage   `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	answer := func(r request) map[string]json.RawMessage {
		reply := map[string]json.RawMessage{}
		if name := route(r.Method, r.Params); name != "" {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Errorf("replay %s: %v", name, err)
			}
			json.Unmarshal(data, &reply)
		} else {
			reply["jsonrpc"] = json.RawMessage(`"2.0"`)
			reply["error"] = json.RawMessage(`{"code":-32601,"message":"the method ` + r.Method + ` does not exist/is not available"}`)
		}
		reply["id"] = r.ID
		return reply
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var out any
		if body = bytes.TrimSpace(body); len(body) > 0 && body[0] == '[' {
			var batch []request
			json.Unmarshal(body, &batch)
			replies := make([]map[string]json.RawMessage, len(batch))
			for i, req := range batch {
				replies[i] = answer(req)
			}
			out = replies
		} else {
			var req request
			json.Unmarshal(body, &req)
			out = answer(req)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return srv
}
