package p2pnet

import (
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
)

func testEnode(t *testing.T, port int) *enode.Node {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return enode.NewV4(&key.PublicKey, net.IP{10, 0, 0, 1}, port, port)
}

func TestGoodPeersPersist(t *testing.T) {
	file := filepath.Join(t.TempDir(), "good-peers.txt")
	g := loadGoodPeers(file)
	a, b := testEnode(t, 30303), testEnode(t, 30304)
	if !g.add(a) || !g.add(b) {
		t.Fatal("new peers not added")
	}
	moved := enode.NewV4(a.Pubkey(), net.IP{10, 0, 0, 2}, 30305, 30305)
	if g.add(moved) {
		t.Fatal("known node ID added twice")
	}
	got := loadGoodPeers(file).nodes()
	if len(got) != 2 || got[0].ID() != b.ID() || got[1].URLv4() != moved.URLv4() {
		t.Fatalf("reloaded %v, want [b, a at its new address]", got)
	}
	for i := 0; i < maxGoodPeers+3; i++ {
		g.add(testEnode(t, 31000+i))
	}
	if n := len(loadGoodPeers(file).nodes()); n != maxGoodPeers {
		t.Fatalf("kept %d peers, want %d", n, maxGoodPeers)
	}
}

// State requests go to eth/69 peers and peers that served state first; other
// requests keep the plain load/latency order.
func TestCandidatesPreferStatePeers(t *testing.T) {
	n := testNode()
	mk := func(id string, latency int64) *peer {
		rw, _ := p2p.MsgPipe()
		pp := &peer{id: id, ethRW: rw, snapRW: rw, connected: time.Now()}
		pp.latency.Store(latency)
		n.peers[id] = pp
		return pp
	}
	fast := mk("fast", 100)
	v69 := mk("eth69", 900)
	v69.ethVer.Store(eth.ETH69)
	served := mk("served", 800)
	served.served.Store(time.Now().UnixNano())

	snapOrder := n.candidates(true)
	if snapOrder[0] != served || snapOrder[1] != v69 || snapOrder[2] != fast {
		t.Errorf("state order %s %s %s, want served eth69 fast", snapOrder[0].id, snapOrder[1].id, snapOrder[2].id)
	}
	if ethOrder := n.candidates(false); ethOrder[0] != fast {
		t.Errorf("eth order starts with %s, want fast", ethOrder[0].id)
	}
}

// A remembered peer that is evicted for not serving state is forgotten, so
// it is not dialled again on every start.
func TestEvictForgetsGoodPeer(t *testing.T) {
	n := testNode()
	n.good = loadGoodPeers(filepath.Join(t.TempDir(), "good-peers.txt"))
	keep, bad := testEnode(t, 30303), testEnode(t, 30304)
	n.good.add(keep)
	n.good.add(bad)
	p := p2p.NewPeer(bad.ID(), "test", nil)
	pp := &peer{id: p.ID().String(), p: p, connected: time.Now().Add(-time.Hour)}
	for i := 0; i < evictStrikes; i++ {
		n.strikeSilent(pp)
	}
	if !n.isEvicted(bad.ID()) {
		t.Fatal("silent peer not evicted")
	}
	got := loadGoodPeers(n.good.file).nodes()
	if len(got) != 1 || got[0].ID() != keep.ID() {
		t.Fatalf("remembered %v, want only the peer that was not evicted", got)
	}
}

// Remembered peers that are not connected goodPeerGrace after the start are
// forgotten; connected ones are kept.
func TestUnconnectedGoodPeersForgotten(t *testing.T) {
	defer func(d time.Duration) { goodPeerGrace = d }(goodPeerGrace)
	defer func(c time.Duration) { goodPeerCheck = c }(goodPeerCheck)
	goodPeerGrace, goodPeerCheck = 300*time.Millisecond, 20*time.Millisecond
	dir := t.TempDir()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	key, _ := crypto.GenerateKey()
	gone := enode.NewV4(&key.PublicKey, net.IP{127, 0, 0, 1}, port, 0)
	here := testEnode(t, 30303)
	g := loadGoodPeers(filepath.Join(dir, "good-peers.txt"))
	g.add(gone)
	g.add(here)

	n, err := New(newConfig(dir))
	if err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	n.peers[here.ID().String()] = &peer{id: here.ID().String(), connected: time.Now()}
	n.mu.Unlock()
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Stop)
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := loadGoodPeers(g.file).nodes()
		if len(got) == 1 && got[0].ID() == here.ID() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("remembered %v after the grace period, want only the connected peer", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A remembered peer that was connected at the start and leaves later, without
// being evicted, is forgotten once it has been gone for goodPeerGrace. A peer
// that stays connected is kept.
func TestGoodPeerForgottenAfterLeaving(t *testing.T) {
	defer func(g, c time.Duration) { goodPeerGrace, goodPeerCheck = g, c }(goodPeerGrace, goodPeerCheck)
	goodPeerGrace, goodPeerCheck = 300*time.Millisecond, 20*time.Millisecond
	dir := t.TempDir()
	leaver, stayer := testEnode(t, 30303), testEnode(t, 30304)
	g := loadGoodPeers(filepath.Join(dir, "good-peers.txt"))
	g.add(leaver)
	g.add(stayer)

	n, err := New(newConfig(dir))
	if err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	for _, nd := range []*enode.Node{leaver, stayer} {
		n.peers[nd.ID().String()] = &peer{id: nd.ID().String(), connected: time.Now()}
	}
	n.mu.Unlock()
	if err := n.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Stop)
	// Both stay connected past the first grace period.
	time.Sleep(3 * goodPeerGrace)
	if got := loadGoodPeers(g.file).nodes(); len(got) != 2 {
		t.Fatalf("remembered %v while both were connected, want both", got)
	}
	n.mu.Lock()
	delete(n.peers, leaver.ID().String())
	n.mu.Unlock()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := loadGoodPeers(g.file).nodes()
		if len(got) == 1 && got[0].ID() == stayer.ID() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("remembered %v after the peer left, want only the peer that stayed", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Built-in state peers are used while few peers are remembered.
func TestSeedGoodPeers(t *testing.T) {
	file := filepath.Join(t.TempDir(), "good-peers.txt")
	var urls []string
	for i := 0; i < maxGoodPeers+2; i++ {
		urls = append(urls, testEnode(t, 30303+i).URLv4())
	}
	g := loadGoodPeers(file)
	if err := g.seed(urls); err != nil || len(g.nodes()) != maxGoodPeers {
		t.Fatalf("empty list seeded with %d peers (%v), want %d", len(g.nodes()), err, maxGoodPeers)
	}
	g = loadGoodPeers(file)
	first := testEnode(t, 31000)
	g.add(first)
	if err := g.seed(append([]string{first.URLv4()}, urls[:2]...)); err != nil {
		t.Fatal(err)
	}
	if got := g.nodes(); len(got) != 3 || got[0].ID() != first.ID() {
		t.Fatalf("short list seeded to %v, want the remembered peer first and no duplicate", got)
	}
	g = loadGoodPeers("")
	for i := 0; i < minGoodPeers; i++ {
		g.add(testEnode(t, 32000+i))
	}
	if err := g.seed(urls); err != nil || len(g.nodes()) != minGoodPeers {
		t.Fatalf("list with enough peers changed to %d (%v)", len(g.nodes()), err)
	}
	if err := loadGoodPeers("").seed([]string{"enode://bad"}); err == nil {
		t.Fatal("bad URL accepted")
	}
}
