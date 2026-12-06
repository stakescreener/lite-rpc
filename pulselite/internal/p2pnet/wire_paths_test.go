package p2pnet

import (
	"context"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/eth/protocols/snap"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/pulsechainlite/pulselite/internal/metrics"
)

// TestNewParsesBootnodes passes valid bootnode URLs to the p2p server.
func TestNewParsesBootnodes(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	boot := enode.NewV4(&key.PublicKey, net.IPv4(127, 0, 0, 1), 30303, 30303)
	cfg := newConfig(t.TempDir())
	cfg.Bootnodes = []string{boot.URLv4()}
	n, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	got := n.srv.Config.BootstrapNodes
	if len(got) != 1 || got[0].ID() != boot.ID() || got[0].TCP() != 30303 {
		t.Fatalf("bootstrap nodes %v, want [%v]", got, boot)
	}
}

// TestEvictBannedPeerOnce counts and disconnects a peer only on its first
// eviction while the ban lasts.
func TestEvictBannedPeerOnce(t *testing.T) {
	n := wireNode()
	p := p2p.NewPeer(enode.ID{7}, "test", nil)
	pp := &peer{id: p.ID().String(), p: p, connected: time.Now()}
	before := metrics.P2PEvicted.Value()
	n.evict(pp, evictBan)
	n.evict(pp, evictBan)
	if got := metrics.P2PEvicted.Value() - before; got != 1 {
		t.Fatalf("evicted counter rose by %d, want 1", got)
	}
	if !n.isEvicted(p.ID()) {
		t.Fatal("peer not banned")
	}
}

// TestHandshakeTimesOut fails the handshake when the remote reads the
// status but sends none within 5 seconds.
func TestHandshakeTimesOut(t *testing.T) {
	t.Parallel()
	n := wireNode()
	local, remote := p2p.MsgPipe()
	defer remote.Close()
	go func() {
		if msg, err := remote.ReadMsg(); err == nil {
			msg.Discard()
		}
	}()
	start := time.Now()
	wantErr(t, n.handshake(local, eth.ETH68), "handshake timeout")
	if d := time.Since(start); d < 5*time.Second {
		t.Fatalf("timed out after %v, want 5s", d)
	}
}

// TestRunEthFailedHandshake ends the eth protocol and registers no peer
// when the remote's first message is not a status.
func TestRunEthFailedHandshake(t *testing.T) {
	n := wireNode()
	p := p2p.NewPeer(enode.ID{8}, "test", []p2p.Cap{{Name: eth.ProtocolName, Version: eth.ETH68}})
	local, remote := p2p.MsgPipe()
	defer remote.Close()
	done := make(chan error, 1)
	go func() { done <- n.runEth(p, local, eth.ETH68) }()
	go func() {
		if msg, err := remote.ReadMsg(); err == nil {
			msg.Discard()
		}
	}()
	if err := p2p.Send(remote, eth.GetBlockHeadersMsg, &eth.GetBlockHeadersPacket{RequestId: 1}); err != nil {
		t.Fatal(err)
	}
	wantErr(t, waitErr(t, done), fmt.Sprintf("first message is not status (code %d)", eth.GetBlockHeadersMsg))
	if e, s := n.PeerCount(); e != 0 || s != 0 {
		t.Fatalf("PeerCount = %d, %d, want 0, 0", e, s)
	}
}

// TestEmptyAccountRangeTriesNextPeer sends the request to the next peer at
// once when the first answers an empty account range.
func TestEmptyAccountRangeTriesNextPeer(t *testing.T) {
	n := wireNode()
	var emptyAsked, goodAsked atomic.Int32
	empty := connectPeer(t, n, 1, true, nil, snapReply(func(_, id uint64) (uint64, any) {
		emptyAsked.Add(1)
		return snap.AccountRangeMsg, &snap.AccountRangePacket{ID: id}
	}))
	good := connectPeer(t, n, 2, true, nil, snapReply(func(_, id uint64) (uint64, any) {
		goodAsked.Add(1)
		return snap.AccountRangeMsg, &snap.AccountRangePacket{ID: id, Proof: [][]byte{{0x01}}}
	}))
	n.mu.RLock()
	ep, gp := n.peers[empty.id], n.peers[good.id]
	n.mu.RUnlock()
	ep.latency.Store(1)
	gp.latency.Store(1000)

	start := time.Now()
	res, err := n.AccountRange(fetchCtx(t), common.Hash{1}, common.Hash{2})
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d >= snapHedge {
		t.Fatalf("answered after %v, want before the %v hedge", d, snapHedge)
	}
	if len(res.Proof) != 1 || len(res.Proof[0]) != 1 || res.Proof[0][0] != 0x01 {
		t.Fatalf("result = %+v", res)
	}
	if emptyAsked.Load() != 1 || goodAsked.Load() != 1 {
		t.Fatalf("asked empty peer %d and good peer %d times, want 1 and 1", emptyAsked.Load(), goodAsked.Load())
	}
}

// TestEmptyBodiesFail fails a bodies request after the retry when the only
// peer answers no bodies.
func TestEmptyBodiesFail(t *testing.T) {
	n := wireNode()
	var asked atomic.Int32
	w := connectPeer(t, n, 1, false, bodiesReply(func([]common.Hash) []*eth.BlockBody {
		asked.Add(1)
		return nil
	}), nil)
	checked := false
	_, err := n.Bodies(fetchCtx(t), []common.Hash{{1}}, func([]*eth.BlockBody) error {
		checked = true
		return nil
	})
	wantErr(t, err, "peer "+w.shortID()+": empty response")
	if asked.Load() != 2 || checked {
		t.Fatalf("asked %d times, check called %v; want 2 times, false", asked.Load(), checked)
	}
}

// TestRequestStopsOnContextDone returns the context error while a peer has
// not answered yet.
func TestRequestStopsOnContextDone(t *testing.T) {
	n := wireNode()
	connectPeer(t, n, 1, true, nil, snapReply(func(_, _ uint64) (uint64, any) {
		return 0, nil // never answers
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := n.AccountRange(ctx, common.Hash{1}, common.Hash{2})
	if err != context.DeadlineExceeded {
		t.Fatalf("err = %v, want %v", err, context.DeadlineExceeded)
	}
}

// TestRetryStopsOnContextDone returns the context error when it ends during
// the pause before the retry.
func TestRetryStopsOnContextDone(t *testing.T) {
	n := wireNode()
	var asked atomic.Int32
	connectPeer(t, n, 1, true, nil, snapReply(func(_, id uint64) (uint64, any) {
		asked.Add(1)
		return snap.AccountRangeMsg, &snap.AccountRangePacket{ID: id}
	}))
	ctx, cancel := context.WithTimeout(context.Background(), retryDelay/3)
	defer cancel()
	_, err := n.AccountRange(ctx, common.Hash{1}, common.Hash{2})
	if err != context.DeadlineExceeded || asked.Load() != 1 {
		t.Fatalf("err = %v after %d requests, want %v after 1", err, asked.Load(), context.DeadlineExceeded)
	}
}

// TestDiscoveryResolvesRecords dials a node that discovery found and whose
// record advertises PulseChain, and never connects to a banned node.
func TestDiscoveryResolvesRecords(t *testing.T) {
	node := func(boot ...*enode.Node) *Node {
		l, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := l.LocalAddr().(*net.UDPAddr).Port
		l.Close()
		cfg := newConfig(t.TempDir())
		cfg.ListenPort = port
		for _, b := range boot {
			cfg.Bootnodes = append(cfg.Bootnodes, b.URLv4())
		}
		n, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	start := func(n *Node) {
		if err := n.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(n.Stop)
	}
	banned, good := node(), node()
	start(banned)
	start(good)
	n := node(banned.srv.Self(), good.srv.Self())
	n.ban(banned.srv.Self().ID(), evictBan)
	start(n)

	connected := func(id enode.ID) bool {
		n.mu.RLock()
		defer n.mu.RUnlock()
		pp := n.peers[id.String()]
		return pp != nil && pp.rw(false) != nil && pp.rw(true) != nil
	}
	deadline := time.Now().Add(20 * time.Second)
	for !connected(good.srv.Self().ID()) {
		if time.Now().After(deadline) {
			t.Fatal("did not connect to the discovered node within 20 seconds")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if connected(banned.srv.Self().ID()) {
		t.Fatal("connected to the banned node")
	}
}
