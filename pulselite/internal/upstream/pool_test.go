package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
)

// fakeNode is an in-process upstream. It counts calls and can fail
// eth_getProof or every eth method.
type fakeNode struct {
	head      uint64
	version   string
	proofErr  error
	ethErr    error
	calls     atomic.Int32
	proofArgs atomic.Value // block argument of the last eth_getProof
}

type fakeEth struct{ n *fakeNode }

func (e fakeEth) BlockNumber() (hexutil.Uint64, error) {
	e.n.calls.Add(1)
	if e.n.ethErr != nil {
		return 0, e.n.ethErr
	}
	return hexutil.Uint64(e.n.head), nil
}

func (e fakeEth) GetProof(_ string, _ []string, block string) (map[string]any, error) {
	e.n.calls.Add(1)
	e.n.proofArgs.Store(block)
	if e.n.proofErr != nil {
		return nil, e.n.proofErr
	}
	return map[string]any{"balance": "0x0"}, nil
}

func (e fakeEth) ChainId() (hexutil.Uint64, error) {
	e.n.calls.Add(1)
	if e.n.ethErr != nil {
		return 0, e.n.ethErr
	}
	return 369, nil
}

type fakeWeb3 struct{ n *fakeNode }

func (w fakeWeb3) ClientVersion() string { return w.n.version }

func (n *fakeNode) client(t *testing.T) *rpc.Client {
	t.Helper()
	srv := rpc.NewServer()
	if err := srv.RegisterName("eth", fakeEth{n}); err != nil {
		t.Fatal(err)
	}
	if err := srv.RegisterName("web3", fakeWeb3{n}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Stop)
	return rpc.DialInProc(srv)
}

// closedClient fails every call.
func closedClient(t *testing.T) *rpc.Client {
	c := (&fakeNode{}).client(t)
	c.Close()
	return c
}

func endpoint(p *Pool, name string) *Endpoint {
	for _, e := range p.Endpoints() {
		if e.Name() == name {
			return e
		}
	}
	return nil
}

func TestRecordBenchesFailingEndpoint(t *testing.T) {
	e := &Endpoint{name: "a"}
	boom := errors.New("down")
	e.record(time.Now(), boom)
	e.record(time.Now(), boom)
	if !e.healthy() {
		t.Fatal("benched after two failures")
	}
	e.record(time.Now(), boom)
	if e.healthy() {
		t.Fatal("not benched after three failures")
	}
	if until := time.Until(time.Unix(0, e.disabled.Load())); until < 8*time.Second || until > 9*time.Second {
		t.Fatalf("benched for %v, want 9 s", until)
	}
	e.record(time.Now().Add(-8*time.Millisecond), nil)
	if e.failures.Load() != 0 {
		t.Fatal("success did not reset failures")
	}
	first := e.latency.Load()
	if first < 8000 {
		t.Fatalf("latency %d µs, want at least 8000", first)
	}
	e.record(time.Now(), nil)
	if got := e.latency.Load(); got > first || got < first*7/8 {
		t.Fatalf("latency %d µs after a fast call, want 7/8 of %d plus the sample", got, first)
	}
}

func TestNewPool(t *testing.T) {
	if _, err := NewPool(nil); err == nil || err.Error() != "no upstreams configured" {
		t.Fatalf("err = %v, want no upstreams configured", err)
	}
	p, err := NewPool([]string{"http://node.example:8545/key123456", "http:///nohost"})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Endpoints()) != 2 || p.Endpoints()[0].Name() != "node.example:8545" || p.Endpoints()[1].Name() != "upstream-1" {
		t.Fatalf("names = %s, %s", p.Endpoints()[0].Name(), p.Endpoints()[1].Name())
	}
	if !p.Endpoints()[0].proofs.Load() {
		t.Fatal("new endpoint not assumed to serve proofs")
	}
	_, err = NewPool([]string{"ftp://files.example/secret-key-123"})
	if err == nil || err.Error() != `upstream files.example: no known transport for URL scheme "ftp"` {
		t.Fatalf("err = %v", err)
	}
}

func TestOrdered(t *testing.T) {
	p := NewPoolFromClients(map[string]*rpc.Client{"a": nil, "b": nil, "c": nil})
	endpoint(p, "b").proofs.Store(false)
	endpoint(p, "a").disabled.Store(time.Now().Add(time.Minute).UnixNano())
	for i := 0; i < 3; i++ {
		got := p.ordered(true)
		if len(got) != 2 || got[0].Name() != "c" || got[1].Name() != "a" {
			t.Fatalf("ordered(proofs) = %s, %s; want the healthy endpoint first", got[0].Name(), got[1].Name())
		}
	}
	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		got := p.ordered(false)
		if len(got) != 3 || got[2].Name() != "a" {
			t.Fatalf("ordered = %v", got)
		}
		seen[got[0].Name()] = true
	}
	if !seen["b"] || !seen["c"] {
		t.Fatalf("healthy endpoints not rotated: %v", seen)
	}
	endpoint(p, "a").proofs.Store(false)
	endpoint(p, "c").proofs.Store(false)
	if got := p.ordered(true); got != nil {
		t.Fatalf("ordered without proof endpoints = %v", got)
	}
	ctx := context.Background()
	var out any
	if err := p.Call(ctx, &out, true, "eth_getProof"); err == nil || err.Error() != "no suitable upstream endpoint" {
		t.Fatalf("Call err = %v", err)
	}
	if err := p.Batch(ctx, true, []rpc.BatchElem{{Method: "eth_getProof"}}); err == nil || err.Error() != "no suitable upstream endpoint" {
		t.Fatalf("Batch err = %v", err)
	}
	if err := p.Batch(ctx, true, nil); err != nil {
		t.Fatalf("empty Batch err = %v", err)
	}
}

func TestCallFailsOver(t *testing.T) {
	good := &fakeNode{head: 100}
	p := NewPoolFromClients(map[string]*rpc.Client{"a": closedClient(t), "b": good.client(t)})
	ctx := context.Background()
	for i := 0; i < 4; i++ { // both rotation orders
		var head hexutil.Uint64
		if err := p.Call(ctx, &head, false, "eth_blockNumber"); err != nil || head != 100 {
			t.Fatalf("call %d: head %d, %v", i, head, err)
		}
	}
	if endpoint(p, "a").failures.Load() == 0 {
		t.Fatal("failing endpoint not recorded")
	}

	// Application errors are returned but do not count against the endpoint.
	good.ethErr = errors.New("execution reverted")
	only := NewPoolFromClients(map[string]*rpc.Client{"b": good.client(t)})
	var head hexutil.Uint64
	if err := only.Call(ctx, &head, false, "eth_blockNumber"); err == nil || err.Error() != "upstream b: execution reverted" {
		t.Fatalf("err = %v", err)
	}
	if endpoint(only, "b").failures.Load() != 0 {
		t.Fatal("application error benched the endpoint")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.Call(cctx, &head, false, "eth_blockNumber"); err != context.Canceled {
		t.Fatalf("cancelled call err = %v, want %v", err, context.Canceled)
	}
}

func TestBroadcast(t *testing.T) {
	a, b := &fakeNode{head: 1}, &fakeNode{head: 2}
	p := NewPoolFromClients(map[string]*rpc.Client{"a": a.client(t), "b": b.client(t), "c": closedClient(t)})
	var id hexutil.Uint64
	if err := p.Broadcast(context.Background(), &id, "eth_chainId"); err != nil || id != 369 {
		t.Fatalf("broadcast: %d, %v", id, err)
	}
	if a.calls.Load() != 1 || b.calls.Load() != 1 {
		t.Fatalf("calls a=%d b=%d, want 1 each", a.calls.Load(), b.calls.Load())
	}
	a.ethErr, b.ethErr = errors.New("nonce too low"), errors.New("nonce too low")
	err := NewPoolFromClients(map[string]*rpc.Client{"a": a.client(t), "b": b.client(t)}).Broadcast(context.Background(), &id, "eth_chainId")
	if err == nil || err.Error() != "upstream b: nonce too low" {
		t.Fatalf("err = %v, want the last endpoint's error", err)
	}
}

func TestBatchRetriesOnOtherEndpoints(t *testing.T) {
	bad := &fakeNode{ethErr: errors.New("missing trie node")}
	good := &fakeNode{head: 7}
	p := NewPoolFromClients(map[string]*rpc.Client{"a": bad.client(t), "b": good.client(t)})
	elems := make([]rpc.BatchElem, 5)
	heads := make([]hexutil.Uint64, 5)
	for i := range elems {
		elems[i] = rpc.BatchElem{Method: "eth_blockNumber", Result: &heads[i]}
	}
	for round := 0; round < 2; round++ { // both endpoint orders
		if err := p.Batch(context.Background(), false, elems); err != nil {
			t.Fatal(err)
		}
	}
	for i, h := range heads {
		if h != 7 || elems[i].Error != nil {
			t.Fatalf("element %d: head %d, err %v", i, h, elems[i].Error)
		}
	}

	allBad := NewPoolFromClients(map[string]*rpc.Client{"a": bad.client(t), "c": closedClient(t)})
	err := allBad.Batch(context.Background(), false, elems)
	if err == nil {
		t.Fatal("batch on failing endpoints succeeded")
	}
	first := elems[0].Error
	if want := fmt.Sprintf("5/5 upstream requests failed, first: %v", first); err.Error() != want {
		t.Fatalf("err = %v, want %s", err, want)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Batch(ctx, false, elems); err != context.Canceled {
		t.Fatalf("cancelled batch err = %v", err)
	}
}

func TestProbe(t *testing.T) {
	geth := &fakeNode{head: 1000, version: "Geth/v1.13.0"}
	erigon := &fakeNode{head: 1000, version: "erigon/2.60.0"}
	noProofs := &fakeNode{head: 1000, version: "Geth/v1.13.0", proofErr: errors.New("missing trie node")}
	p := NewPoolFromClients(map[string]*rpc.Client{
		"geth": geth.client(t), "erigon": erigon.client(t), "noproofs": noProofs.client(t), "down": closedClient(t),
	})
	p.Probe(context.Background())
	if !endpoint(p, "geth").proofs.Load() || endpoint(p, "erigon").proofs.Load() || endpoint(p, "noproofs").proofs.Load() {
		t.Fatal("historical proof support misdetected")
	}
	if got := geth.proofArgs.Load(); got != "0x3a8" {
		t.Fatalf("probe asked for block %v, want 64 below the head (0x3a8)", got)
	}
	if erigon.proofArgs.Load() != nil {
		t.Fatal("erigon was asked for a historical proof")
	}
	if down := endpoint(p, "down"); down.failures.Load() != 1 || !down.proofs.Load() {
		t.Fatalf("unreachable endpoint: failures %d, proofs %v", down.failures.Load(), down.proofs.Load())
	}

	// No endpoint with proofs is logged, not fatal.
	none := NewPoolFromClients(map[string]*rpc.Client{"erigon": erigon.client(t)})
	none.Probe(context.Background())
	if endpoint(none, "erigon").proofs.Load() {
		t.Fatal("erigon marked as serving proofs")
	}
}

func TestTransportErr(t *testing.T) {
	appErr := &redactedRPCError{msg: "execution reverted", code: 3}
	for _, c := range []struct {
		err  error
		want error
	}{
		{nil, nil},
		{appErr, nil},
		{errors.New("header not found"), nil},
		{io.EOF, io.EOF},
	} {
		if got := transportErr(c.err); got != c.want {
			t.Errorf("transportErr(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestClassify(t *testing.T) {
	op := func(err error) error {
		return &net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: err}}
	}
	for _, c := range []struct {
		err  error
		want string
	}{
		{context.DeadlineExceeded, "timeout"},
		{fmt.Errorf("post: %w", context.Canceled), "canceled"},
		{rpc.HTTPError{Status: "429 Too Many Requests", StatusCode: 429}, "http status 429 Too Many Requests"},
		{&rpc.HTTPError{Status: "502 Bad Gateway", StatusCode: 502}, "http status 502 Bad Gateway"},
		{&url.Error{Op: "Post", URL: "http://x", Err: &net.DNSError{Err: "no such host", Name: "x"}}, "dns lookup failed"},
		{op(syscall.ECONNREFUSED), "connection refused"},
		{op(syscall.ECONNRESET), "connection reset"},
		{&url.Error{Op: "Post", URL: "http://x", Err: io.ErrUnexpectedEOF}, "connection closed"},
		{timeoutErr{}, "timeout"},
		{errors.New("other"), "request failed"},
	} {
		if got := classify(c.err); got != c.want {
			t.Errorf("classify(%v) = %q, want %q", c.err, got, c.want)
		}
	}
	err := sanitize("http://h.example/k", "h.example", fmt.Errorf("read: %w", context.DeadlineExceeded))
	if err == nil || err.Error() != "upstream h.example: timeout" {
		t.Fatalf("sanitize deadline = %v", err)
	}
}

func TestRedactHelpers(t *testing.T) {
	if got := Redact("::bad"); got != "<redacted>" {
		t.Fatalf("Redact = %q", got)
	}
	if got := RedactAll([]string{"https://a.example/key", "wss://u:p@b.example:8546/x?k=v"}); got != "https://a.example,wss://b.example:8546" {
		t.Fatalf("RedactAll = %q", got)
	}
	if got := hostOf("::bad"); got != "" {
		t.Fatalf("hostOf = %q", got)
	}
	if got := secrets("::bad"); len(got) != 1 || got[0] != "::bad" {
		t.Fatalf("secrets = %q", got)
	}
	if got := urlParts("::bad"); len(got) != 1 || got[0] != "::bad" {
		t.Fatalf("urlParts = %q", got)
	}
}
