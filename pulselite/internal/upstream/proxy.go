package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Upstream mode proxies the public JSON-RPC endpoint: request bodies (single
// calls and batches) are sent as they are to the trusted upstreams, and their
// answers are returned unverified.

// MaxProxyBody limits proxied request and response bodies.
const MaxProxyBody = 64 << 20

var proxyClient = &http.Client{} // timeouts come from the request context

func (e *Endpoint) proxies() bool {
	u, err := url.Parse(e.URL)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https")
}

// CanProxy reports whether an endpoint can be proxied to (HTTP or HTTPS).
func (p *Pool) CanProxy() bool {
	for _, e := range p.eps {
		if e.proxies() {
			return true
		}
	}
	return false
}

// Proxy sends a JSON-RPC request body to the HTTP(S) endpoints in turn and
// returns the first answer: a JSON reply with status 200 or 400, including
// JSON-RPC errors inside it. A refusal is tried on the next endpoint; a JSON
// refusal is the answer when every endpoint fails.
func (p *Pool) Proxy(ctx context.Context, body []byte) ([]byte, error) {
	var lastErr error = errors.New("no HTTP(S) upstream endpoint")
	var refused []byte
	for _, e := range p.ordered(false) {
		if !e.proxies() {
			continue
		}
		start := time.Now()
		out, err := e.proxy(ctx, body, p.Timeout)
		// A provider may refuse one method only: a refusal is recorded
		// neither as a failure nor as a success.
		if ref := (*refusal)(nil); errors.As(err, &ref) {
			if ref.body != nil {
				refused = ref.body
			}
		} else {
			e.record(start, err)
		}
		if err == nil {
			return out, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if refused != nil {
		return refused, nil
	}
	return nil, lastErr
}

// refusal is a 4xx reply that refuses this request only: 413 for a body over
// the upstream's size limit (geth answers it in plain text), or another 4xx
// with a JSON body, such as 403 for a method a provider does not serve. body
// is nil when the reply is not JSON. 401 and 407 (bad credentials) are
// endpoint failures instead.
type refusal struct {
	host   string
	status int
	body   []byte
}

func (r *refusal) Error() string { return "upstream " + r.host + ": " + httpStatus(r.status) }

func (e *Endpoint) proxy(ctx context.Context, body []byte, timeout time.Duration) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, e.URL, bytes.NewReader(body))
	if err != nil {
		return nil, e.sanitize(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := proxyClient.Do(req)
	if err != nil {
		return nil, e.sanitize(err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, MaxProxyBody+1))
	if err != nil {
		return nil, e.sanitize(err)
	}
	switch {
	case len(out) > MaxProxyBody:
		return nil, &TransportError{Host: e.name, Reason: "response too large"}
	case resp.StatusCode >= 500, resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode == http.StatusRequestTimeout,
		resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusProxyAuthRequired:
		return nil, &TransportError{Host: e.name, Reason: httpStatus(resp.StatusCode)}
	case resp.StatusCode == http.StatusRequestEntityTooLarge:
		ref := &refusal{host: e.name, status: resp.StatusCode}
		if json.Valid(out) {
			ref.body = scrubBody(e.URL, out)
		}
		return nil, ref
	case !json.Valid(out):
		return nil, &TransportError{Host: e.name, Reason: httpStatus(resp.StatusCode) + ", not JSON"}
	case resp.StatusCode >= 400 && resp.StatusCode != http.StatusBadRequest:
		return nil, &refusal{host: e.name, status: resp.StatusCode, body: scrubBody(e.URL, out)}
	// 200 and 400 are answers. geth and Erigon send every JSON-RPC error with
	// 200; some providers use 400, and passing it on is the existing behavior.
	case resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusBadRequest:
		return nil, &TransportError{Host: e.name, Reason: httpStatus(resp.StatusCode)}
	}
	return scrubBody(e.URL, out), nil
}

// scrubBody replaces the endpoint's secrets (API keys in the path or query,
// credentials) in an answer, in case the upstream echoes its URL in an error.
// Results are hex encoded, so only error texts can contain them. If a secret
// is still in the answer after that (JSON-escaped, percent-encoded another
// way or in another letter case), every reply in it fails closed to
// "upstream <host>: request failed".
func scrubBody(raw string, out []byte) []byte {
	s := string(out)
	clean := scrub(raw, s)
	if bodyLeaks(raw, clean) {
		// Scrubbing is best-effort; what it missed must not get out.
		return errorReplies([]byte(clean), "upstream "+hostOf(raw)+": request failed")
	}
	if clean == s {
		return out
	}
	return []byte(clean)
}

// bodyLeaks reports whether a JSON answer, with its strings decoded and
// ignoring case and the redaction marks, contains a secret part of raw.
func bodyLeaks(raw, body string) bool {
	if strings.Contains(body, `\`) {
		var v any
		if json.Unmarshal([]byte(body), &v) == nil {
			body = fmt.Sprint(v)
		}
	}
	m := strings.ToLower(strings.ReplaceAll(body, redactedMark, " "))
	for _, s := range secrets(raw) {
		for _, f := range []string{s, url.PathEscape(s), url.QueryEscape(s)} {
			if strings.Contains(m, strings.ToLower(f)) {
				return true
			}
		}
	}
	return false
}

// ProxyHandler serves JSON-RPC over HTTP by proxying each POST body to the
// pool. When no upstream answers, every request in the body gets a JSON-RPC
// error naming the reason.
func (p *Pool) ProxyHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxProxyBody))
		if err != nil {
			http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
			return
		}
		out, err := p.Proxy(r.Context(), body)
		if err != nil {
			out = errorReplies(body, fmt.Sprintf("upstream unavailable: %v", err))
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(out)
	})
}

type errorReply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// errorReplies answers every request in body (one call or a batch) with msg.
func errorReplies(body []byte, msg string) []byte {
	mk := func(id json.RawMessage) errorReply {
		r := errorReply{JSONRPC: "2.0", ID: id}
		if len(id) == 0 {
			r.ID = json.RawMessage("null")
		}
		r.Error.Code, r.Error.Message = -32000, msg
		return r
	}
	var out any
	trimmed := bytes.TrimSpace(body)
	// Items are decoded one by one: one that is not an object still gets a
	// reply, as in a JSON-RPC server.
	var batch []json.RawMessage
	if strings.HasPrefix(string(trimmed), "[") && json.Unmarshal(trimmed, &batch) == nil && len(batch) > 0 {
		replies := make([]errorReply, len(batch))
		for i, raw := range batch {
			var req struct {
				ID json.RawMessage `json:"id"`
			}
			json.Unmarshal(raw, &req)
			replies[i] = mk(req.ID)
		}
		out = replies
	} else {
		var one struct {
			ID json.RawMessage `json:"id"`
		}
		json.Unmarshal(trimmed, &one)
		out = mk(one.ID)
	}
	enc, _ := json.Marshal(out)
	return enc
}
