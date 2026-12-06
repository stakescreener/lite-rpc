package p2pnet

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/protocols/snap"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/params"
)

// failRW fails every write.
type failRW struct{ err error }

func (f failRW) ReadMsg() (p2p.Msg, error) { return p2p.Msg{}, f.err }
func (f failRW) WriteMsg(p2p.Msg) error    { return f.err }

func sendAccountRange(rw p2p.MsgReadWriter, id uint64) error {
	return p2p.Send(rw, snap.GetAccountRangeMsg, &snap.GetAccountRangePacket{ID: id})
}

func TestAttemptTimeoutPenalisesPeer(t *testing.T) {
	n, honest, rw, _ := bindingNode()
	errc := make(chan error, 1)
	go func() {
		_, err := n.attempt(context.Background(), "account", honest, true, snap.AccountRangeMsg, 40*time.Millisecond,
			sendAccountRange, func(any) error { return nil })
		errc <- err
	}()
	id := rw.next(t)
	wantErr(t, <-errc, "peer aaaaaaaa: request timeout")
	if got := honest.fails.Load(); got != 1 {
		t.Fatalf("fails = %d, want 1", got)
	}
	if got, want := honest.latency.Load(), int64(10*time.Millisecond/time.Microsecond); got != want {
		t.Fatalf("latency = %d µs, want %d", got, want)
	}
	if got := honest.inflite.Load(); got != 0 {
		t.Fatalf("in flight = %d, want 0", got)
	}
	n.pmu.Lock()
	_, pending := n.pending[id]
	n.pmu.Unlock()
	if pending {
		t.Fatal("timed out request still pending")
	}
	// A late answer to the timed-out request counts as unsolicited.
	n.deliver(honest, true, snap.AccountRangeMsg, id, &snap.AccountRangePacket{ID: id})
	if got := honest.fails.Load(); got != 2 {
		t.Fatalf("fails after late answer = %d, want 2", got)
	}
}

func TestAttemptSendFailure(t *testing.T) {
	n := &Node{pending: make(map[uint64]*pendingReq)}
	broken := &peer{id: "cccccccccccccccc", ethRW: failRW{errors.New("broken pipe")}, snapRW: failRW{errors.New("broken pipe")}}
	_, err := n.attempt(context.Background(), "account", broken, true, snap.AccountRangeMsg, time.Second,
		sendAccountRange, func(any) error { return nil })
	wantErr(t, err, "peer cccccccc: broken pipe")
	if got := broken.fails.Load(); got != 1 {
		t.Fatalf("fails = %d, want 1", got)
	}
	if len(n.pending) != 0 {
		t.Fatal("failed send left a pending request")
	}
}

func TestAttemptDisconnectedPeer(t *testing.T) {
	n := &Node{pending: make(map[uint64]*pendingReq)}
	gone := &peer{id: "dddddddddddddddd"}
	_, err := n.attempt(context.Background(), "account", gone, true, snap.AccountRangeMsg, time.Second,
		sendAccountRange, func(any) error { return nil })
	wantErr(t, err, "peer disconnected")
	if gone.fails.Load() != 0 || len(n.pending) != 0 {
		t.Fatal("request to a disconnected peer was registered or penalised")
	}
}

func TestAttemptSuccessUpdatesLatency(t *testing.T) {
	n, honest, rw, _ := bindingNode()
	honest.fails.Store(3)
	honest.strikes.Store(2)
	honest.latency.Store(800_000)
	errc := make(chan error, 1)
	go func() {
		_, err := n.attempt(context.Background(), "account", honest, true, snap.AccountRangeMsg, time.Second,
			sendAccountRange, func(any) error { return nil })
		errc <- err
	}()
	id := rw.next(t)
	n.deliver(honest, true, snap.AccountRangeMsg, id, &snap.AccountRangePacket{ID: id})
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if honest.fails.Load() != 0 || honest.strikes.Load() != 0 || honest.served.Load() == 0 {
		t.Fatalf("fails=%d strikes=%d served=%d after success", honest.fails.Load(), honest.strikes.Load(), honest.served.Load())
	}
	// The average keeps 7/8 of the old value and adds 1/8 of the sample,
	// which is below the 1 s timeout.
	if got := honest.latency.Load(); got < 700_000 || got >= 700_000+125_000 {
		t.Fatalf("latency = %d µs, want 700000 plus an eighth of the sample", got)
	}
}

func TestPenaliseBenchesRepeatOffenders(t *testing.T) {
	p := &peer{}
	for i := 0; i < 4; i++ {
		p.penalise(time.Millisecond)
	}
	if p.benched.Load() != 0 {
		t.Fatal("peer benched before its fifth failure")
	}
	if got := p.latency.Load(); got != 4000 {
		t.Fatalf("latency = %d µs, want 4000", got)
	}
	before := time.Now()
	p.penalise(time.Millisecond)
	until := time.Unix(0, p.benched.Load())
	if d := until.Sub(before); d < 2*time.Second || d > 3*time.Second {
		t.Fatalf("benched for %v, want 2 s", d)
	}
	for i := 0; i < 20; i++ {
		p.penalise(0)
	}
	until = time.Unix(0, p.benched.Load())
	if d := time.Until(until); d > 12*time.Second || d < 11*time.Second {
		t.Fatalf("benched for %v, want the 12 s cap", d)
	}
}

func TestCandidatesOrder(t *testing.T) {
	rw := &captureRW{}
	mk := func(id string, inflite int32, latency int64) *peer {
		p := &peer{id: id, ethRW: rw, snapRW: rw}
		p.inflite.Store(inflite)
		p.latency.Store(latency)
		return p
	}
	busy := mk("busy", 1, 1)
	fast := mk("fast", 0, 100)
	unknown := mk("unknown", 0, 0)
	slow := mk("slow", 0, int64(time.Second/time.Microsecond))
	benched := mk("benched", 0, 1)
	benched.benched.Store(time.Now().Add(time.Minute).UnixNano())
	ethOnly := &peer{id: "eth-only", ethRW: rw}
	snapOnly := &peer{id: "snap-only", snapRW: rw}
	n := &Node{peers: map[string]*peer{}}
	for _, p := range []*peer{busy, fast, unknown, slow, benched, ethOnly, snapOnly} {
		n.peers[p.id] = p
	}
	ids := func(ps []*peer) []string {
		var out []string
		for _, p := range ps {
			out = append(out, p.id)
		}
		return out
	}
	got := ids(n.candidates(true))
	want := []string{"fast", "unknown", "slow", "busy"}
	if len(got) != len(want) {
		t.Fatalf("snap candidates = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("snap candidates = %v, want %v", got, want)
		}
	}
	// eth-only peers are eth candidates; the snap-only peer is never one.
	if got := ids(n.candidates(false)); len(got) != 5 || got[0] != "fast" || got[3] != "slow" || got[4] != "busy" {
		t.Fatalf("eth candidates = %v, want fast, unknown and eth-only in either order, slow, busy", got)
	}

	// With only benched peers left, they are used anyway.
	n.peers = map[string]*peer{benched.id: benched}
	if got := ids(n.candidates(true)); len(got) != 1 || got[0] != "benched" {
		t.Fatalf("candidates = %v, want [benched]", got)
	}
}

func TestShortID(t *testing.T) {
	if got := shortID("0123456789"); got != "01234567" {
		t.Fatalf("shortID = %q", got)
	}
	if got := shortID("abc"); got != "abc" {
		t.Fatalf("shortID = %q", got)
	}
}

func newConfig(dir string) Config {
	return Config{
		DataDir:   dir,
		MaxPeers:  5,
		NetworkID: wireNetworkID,
		Chain:     params.PulseChainConfig,
		Genesis:   pulseGenesis(),
		Name:      "pulselite-test",
		Head:      func() *types.Header { return nil },
	}
}

func TestNewPersistsNodeKey(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	n, err := New(newConfig(dir))
	if err != nil {
		t.Fatal(err)
	}
	saved, err := crypto.LoadECDSA(filepath.Join(dir, "nodekey"))
	if err != nil {
		t.Fatalf("node key not saved: %v", err)
	}
	if !saved.Equal(n.srv.PrivateKey) {
		t.Fatal("saved key differs from the node's key")
	}
	again, err := New(newConfig(dir))
	if err != nil {
		t.Fatal(err)
	}
	if !again.srv.PrivateKey.Equal(n.srv.PrivateKey) {
		t.Fatal("second node did not reuse the saved key")
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	cfg := newConfig(t.TempDir())
	cfg.Bootnodes = []string{"enode://nope"}
	_, err := New(cfg)
	wantErr(t, err, `bootnode "enode://nope": does not contain node ID`)

	cfg = newConfig(t.TempDir())
	cfg.NAT = "bogus"
	_, err = New(cfg)
	wantErr(t, err, `unknown mechanism "bogus"`)

	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(newConfig(filepath.Join(file, "data"))); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("err = %v, want %v", err, syscall.ENOTDIR)
	}
}

func TestStartListensAndStops(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	cfg := newConfig(t.TempDir())
	cfg.ListenPort = port
	n, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	if got := n.srv.Self().TCP(); got != port {
		t.Fatalf("listening on %d, want %d", got, port)
	}
	if e, s := n.PeerCount(); e != 0 || s != 0 {
		t.Fatalf("PeerCount = %d, %d, want 0, 0", e, s)
	}
	// A second node cannot take the same port.
	other := cfg
	other.DataDir = t.TempDir()
	clash, err := New(other)
	if err != nil {
		t.Fatal(err)
	}
	if err := clash.Start(); err == nil {
		clash.Stop()
		t.Fatal("second node started on a port in use")
	}
	n.Stop()
}
