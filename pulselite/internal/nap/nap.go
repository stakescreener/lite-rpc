// Package nap lets the node sleep while nobody uses it. A small supervisor
// process owns the public sockets and runs the node as its child. When no
// request came for a while the node exits, which frees its memory and stops its
// traffic and disk writes; the consensus client stops too (see Marker). The
// first request afterwards starts the node again and is answered by it.
//
// While the node is awake it accepts connections directly on the inherited
// sockets, so the supervisor adds nothing to a request.
package nap

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/log"
)

const (
	// ExitAsleep is the exit code with which the node tells the supervisor
	// that it went to sleep. Any other exit ends the supervisor as well.
	ExitAsleep = 75

	// Marker is the file, in the consensus data directory, that exists while
	// the node sleeps. deploy/consensus/lighthouse-run.sh stops the consensus
	// client while it is there.
	Marker = "asleep"

	envChild = "PULSELITE_NAP_CHILD" // "start" or "wake"
	maxPeek  = 64 << 10
)

//go:embed asleep.html
var asleepHTML []byte

// Child reports whether this process is a supervised node, and whether it was
// started by a request.
func Child() (child, woken bool) {
	v := os.Getenv(envChild)
	return v != "", v == "wake"
}

// Listener returns the i-th socket inherited from the supervisor.
func Listener(i int) (net.Listener, error) {
	f := os.NewFile(uintptr(3+i), fmt.Sprintf("nap%d", i))
	if f == nil {
		return nil, errors.New("no inherited socket")
	}
	defer f.Close()
	return net.FileListener(f)
}

// staticMethods have the same answer whether or not the node runs. Wallets
// poll some of them, so they neither wake the node nor keep it awake.
var staticMethods = map[string]bool{
	"eth_chainId": true, "net_version": true, "web3_clientVersion": true,
}

// static reports whether body is a JSON-RPC request with static methods only.
func static(body []byte) bool {
	type call struct {
		Method string `json:"method"`
	}
	var calls []call
	if b := bytes.TrimSpace(body); len(b) > 0 && b[0] == '[' {
		if json.Unmarshal(b, &calls) != nil {
			return false
		}
	} else {
		var c call
		if json.Unmarshal(b, &c) != nil {
			return false
		}
		calls = []call{c}
	}
	for _, c := range calls {
		if !staticMethods[c.Method] {
			return false
		}
	}
	return len(calls) > 0
}

// Use reports whether r is a use of the node: a JSON-RPC request other than a
// static one. The dashboard, status checks and CORS preflights are not.
// The body of r can still be read afterwards.
func Use(r *http.Request) bool {
	if r.Method != http.MethodPost || r.Body == nil {
		return false
	}
	head, err := io.ReadAll(io.LimitReader(r.Body, maxPeek))
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), r.Body), r.Body}
	return err != nil || len(head) == maxPeek || !static(head)
}

// Tracker, in the node, records when it was last used.
type Tracker struct {
	last   atomic.Int64
	active atomic.Int32
	// Hold, when set, delays uses of the node until it is closed, but not
	// longer than HoldMax: a wallet that woke the node gets an answer instead
	// of an error from a node that is still starting.
	Hold    <-chan struct{}
	HoldMax time.Duration
}

// NewTracker returns a tracker that counts from now.
func NewTracker() *Tracker {
	t := new(Tracker)
	t.last.Store(time.Now().UnixNano())
	return t
}

// Wrap records the uses among the requests to h.
func (t *Tracker) Wrap(h http.Handler) http.Handler {
	var limit <-chan struct{}
	if t.Hold != nil {
		ctx, cancel := context.WithTimeout(context.Background(), t.HoldMax)
		time.AfterFunc(t.HoldMax, cancel)
		limit = ctx.Done()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !Use(r) {
			h.ServeHTTP(w, r)
			return
		}
		t.active.Add(1)
		defer func() {
			t.last.Store(time.Now().UnixNano())
			t.active.Add(-1)
		}()
		if t.Hold != nil {
			select {
			case <-t.Hold:
			case <-limit:
			case <-r.Context().Done():
				return
			}
		}
		h.ServeHTTP(w, r)
	})
}

// Idle returns how long the node has not been used.
func (t *Tracker) Idle() time.Duration {
	if t.active.Load() > 0 {
		return 0
	}
	return time.Since(time.Unix(0, t.last.Load()))
}

// WaitIdle returns true once the node has not been used for d, and false when
// ctx ends first.
func (t *Tracker) WaitIdle(ctx context.Context, d time.Duration) bool {
	for {
		left := d - t.Idle()
		if left <= 0 {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(min(left, 10*time.Second)):
		}
	}
}

// gate is a listener that can stop accepting without closing its socket, so
// that another process sharing the socket gets the connections.
type gate struct {
	*net.TCPListener
	mu     sync.Mutex
	open   chan struct{} // closed while open
	closed chan struct{}
	once   sync.Once
}

func newGate(addr string) (*gate, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return &gate{TCPListener: ln.(*net.TCPListener), open: make(chan struct{}), closed: make(chan struct{})}, nil
}

func (g *gate) shut() {
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-g.open:
		g.open = make(chan struct{})
	default:
	}
	g.SetDeadline(time.Unix(1, 0)) // ends a waiting Accept
}

func (g *gate) unshut() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.SetDeadline(time.Time{})
	select {
	case <-g.open:
	default:
		close(g.open)
	}
}

func (g *gate) Accept() (net.Conn, error) {
	for {
		g.mu.Lock()
		open := g.open
		g.mu.Unlock()
		select {
		case <-open:
		case <-g.closed:
			return nil, net.ErrClosed
		}
		c, err := g.TCPListener.Accept()
		if err != nil && errors.Is(err, os.ErrDeadlineExceeded) {
			continue
		}
		return c, err
	}
}

func (g *gate) Close() error {
	g.once.Do(func() { close(g.closed) })
	return g.TCPListener.Close()
}

// Supervisor runs the node and answers for it while it sleeps.
type Supervisor struct {
	RPCAddr     string
	MetricsAddr string // "" = none
	// Static answers static JSON-RPC requests and CORS preflights.
	Static http.Handler
	// Command returns the node's command (default: this program with the same
	// arguments).
	Command func() *exec.Cmd

	mu     sync.Mutex
	asleep bool
	since  time.Time
	wake   chan struct{}
	proxy  *httputil.ReverseProxy
}

// Run runs the node until it exits other than by going to sleep, or until a
// signal arrives, which is passed on to it. It returns the exit code.
func (s *Supervisor) Run(sigs <-chan os.Signal) (int, error) {
	s.wake = make(chan struct{}, 1)
	rpc, err := newGate(s.RPCAddr)
	if err != nil {
		return 1, err
	}
	gates := []*gate{rpc}
	host, port, _ := net.SplitHostPort(rpc.Addr().String())
	if ip := net.ParseIP(host); ip == nil || ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	s.proxy = httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: net.JoinHostPort(host, port)})
	s.proxy.Transport = &http.Transport{DisableKeepAlives: true}
	s.proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		log.Debug("Request to the starting node failed", "err", err)
		http.Error(w, "the node is waking up", http.StatusServiceUnavailable)
	}
	serve := func(g *gate, h http.HandlerFunc) *http.Server {
		srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
		// The next request must go to the node, not to a connection kept here.
		srv.SetKeepAlivesEnabled(false)
		go srv.Serve(g)
		return srv
	}
	defer serve(rpc, s.serveRPC).Close()
	if s.MetricsAddr != "" {
		m, err := newGate(s.MetricsAddr)
		if err != nil {
			return 1, err
		}
		gates = append(gates, m)
		defer serve(m, s.serveStatus).Close()
	}
	var files []*os.File
	for _, g := range gates {
		f, err := g.File()
		if err != nil {
			return 1, err
		}
		defer f.Close()
		files = append(files, f)
	}

	how := "start"
	for {
		cmd := s.command()
		cmd.Env = append(cmd.Environ(), envChild+"="+how)
		cmd.ExtraFiles = files
		for _, g := range gates {
			g.shut()
		}
		if err := cmd.Start(); err != nil {
			return 1, err
		}
		s.set(false)
		done := make(chan struct{})
		go func() {
			cmd.Wait()
			close(done)
		}()
	running:
		for {
			select {
			case sig := <-sigs:
				cmd.Process.Signal(sig)
			case <-done:
				break running
			}
		}
		if code := cmd.ProcessState.ExitCode(); code != ExitAsleep {
			if code < 0 {
				code = 1 // killed by a signal
			}
			return code, nil
		}
		select { // a wake-up left from before
		case <-s.wake:
		default:
		}
		s.set(true)
		log.Info("Asleep; the next request wakes the node up")
		for _, g := range gates {
			g.unshut()
		}
		select {
		case <-sigs:
			return 0, nil
		case <-s.wake:
		}
		log.Info("Waking up")
		how = "wake"
	}
}

func (s *Supervisor) command() *exec.Cmd {
	if s.Command != nil {
		return s.Command()
	}
	self, err := os.Executable()
	if err != nil {
		self = os.Args[0]
	}
	cmd := exec.Command(self, os.Args[1:]...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd
}

func (s *Supervisor) set(asleep bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asleep, s.since = asleep, time.Now()
}

func (s *Supervisor) state() (asleep bool, since time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asleep, s.since
}

// awaken starts the node if it sleeps, and returns when its process runs.
// Connections made from then on are accepted by the node.
func (s *Supervisor) awaken(ctx context.Context) error {
	for {
		asleep, _ := s.state()
		if !asleep {
			return nil
		}
		select {
		case s.wake <- struct{}{}:
		default:
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (s *Supervisor) serveRPC(w http.ResponseWriter, r *http.Request) {
	asleep, _ := s.state()
	switch {
	case asleep && r.Method == http.MethodPost && r.URL.Path == "/wake":
		// The dashboard's button. Other web pages must not use it.
		if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if s.awaken(r.Context()) == nil {
			w.WriteHeader(http.StatusNoContent)
		}
	case asleep && (r.Method == http.MethodGet || r.Method == http.MethodHead) && s.page(w, r):
	case asleep && !Use(r):
		s.Static.ServeHTTP(w, r)
	default:
		if s.awaken(r.Context()) == nil {
			s.proxy.ServeHTTP(w, r)
		}
	}
}

func (s *Supervisor) page(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case "/api/status", "/ready":
		s.serveStatus(w, r)
	case "/", "/dashboard":
		if r.URL.Path == "/" && !strings.Contains(r.Header.Get("Accept"), "text/html") {
			return false
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(asleepHTML)
	default:
		return false
	}
	return true
}

// serveStatus answers status requests: the node is healthy, but not ready.
func (s *Supervisor) serveStatus(w http.ResponseWriter, r *http.Request) {
	_, since := s.state()
	code := http.StatusOK
	if r.URL.Path == "/ready" {
		code = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{
		"ready": false, "state": "asleep", "asleep": true, "asleepSec": int64(time.Since(since).Seconds()),
		"summary": "Asleep: not used for a while. The next request wakes the node up.",
	})
}
