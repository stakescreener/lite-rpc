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
// returns the first answer. Any JSON reply that is not a server error, rate
// limit or timeout is an answer, including JSON-RPC errors inside it.
func (p *Pool) Proxy(ctx context.Context, body []byte) ([]byte, error) {
	var lastErr error = errors.New("no HTTP(S) upstream endpoint")
	for _, e := range p.ordered(false) {
		if !e.proxies() {
			continue
		}
		start := time.Now()
		out, err := e.proxy(ctx, body, p.Timeout)
		e.record(start, err)
		if err == nil {
			return out, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, lastErr
}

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
	case resp.StatusCode >= 500, resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode == http.StatusRequestTimeout:
		return nil, &TransportError{Host: e.name, Reason: httpStatus(resp.StatusCode)}
	case !json.Valid(out):
		return nil, &TransportError{Host: e.name, Reason: httpStatus(resp.StatusCode) + ", not JSON"}
	}
	return scrubBody(e.URL, out), nil
}

// scrubBody replaces the endpoint's secrets (API keys in the path or query,
// credentials) in an answer, in case the upstream echoes its URL in an error.
// Results are hex encoded, so only error texts can contain them.
func scrubBody(raw string, out []byte) []byte {
	s := string(out)
	clean := scrub(raw, s)
	if clean == s {
		return out
	}
	return []byte(clean)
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
	var batch []struct {
		ID json.RawMessage `json:"id"`
	}
	if strings.HasPrefix(string(trimmed), "[") && json.Unmarshal(trimmed, &batch) == nil && len(batch) > 0 {
		replies := make([]errorReply, len(batch))
		for i, req := range batch {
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
