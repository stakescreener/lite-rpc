package p2pnet

import (
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/eth/protocols/snap"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/trie"
)

// connectEth69 attaches a peer that passes the eth/69 status handshake. It
// returns the remote end and the result of the node's protocol handler.
func connectEth69(t *testing.T, n *Node, id byte) (*p2p.MsgPipeRW, chan error) {
	t.Helper()
	p := p2p.NewPeer(enode.ID{id}, "eth69", []p2p.Cap{{Name: eth.ProtocolName, Version: eth.ETH69}})
	local, remote := p2p.MsgPipe()
	t.Cleanup(func() { remote.Close() })
	done := make(chan error, 1)
	go func() { done <- n.runEth(p, local, eth.ETH69) }()
	sent := make(chan error, 1)
	go func() { sent <- p2p.Send(remote, eth.StatusMsg, n.status69()) }()
	var status eth.StatusPacket69
	readMsg(t, remote, eth.StatusMsg, &status)
	if err := waitErr(t, sent); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "eth/69 peer registered", func() bool {
		n.mu.RLock()
		defer n.mu.RUnlock()
		pp := n.peers[p.ID().String()]
		return pp != nil && pp.rw(false) != nil && pp.ethVer.Load() == eth.ETH69
	})
	return remote, done
}

// TestReceiptsFromEth69Peer requests receipts from an eth/69 peer, which
// sends them without blooms, and gets full receipts.
func TestReceiptsFromEth69Peer(t *testing.T) {
	n := wireNode()
	remote, _ := connectEth69(t, n, 1)
	want := types.Receipts{{Type: types.DynamicFeeTxType, Status: 1, CumulativeGasUsed: 21000,
		Logs: []*types.Log{{Address: common.Address{1}, Topics: []common.Hash{{2}}, Data: []byte{3}}}}}
	want[0].Bloom = types.CreateBloom(want[0])
	go serve(remote, func(msg p2p.Msg) (uint64, any) {
		var req eth.GetReceiptsPacket
		if msg.Code != eth.GetReceiptsMsg || msg.Decode(&req) != nil {
			return 0, nil
		}
		return eth.ReceiptsMsg, &eth.ReceiptsPacket[*eth.ReceiptList69]{
			RequestId: req.RequestId, List: []*eth.ReceiptList69{eth.NewReceiptList69(want)}}
	})
	got, err := n.Receipts(fetchCtx(t), []common.Hash{{1}}, func([]types.Receipts) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got[0]) != 1 || got[0][0].Bloom != want[0].Bloom {
		t.Fatalf("receipts = %+v, want %+v", got, want)
	}
	if types.DeriveSha(got[0], trie.NewStackTrie(nil)) != types.DeriveSha(want, trie.NewStackTrie(nil)) {
		t.Fatal("receipts root differs")
	}
}

// TestBadEth69ReceiptsDropPeer ends the protocol on receipts that do not
// decode and on receipts of an unknown transaction type.
func TestBadEth69ReceiptsDropPeer(t *testing.T) {
	t.Run("undecodable", func(t *testing.T) {
		remote, done := connectEth69(t, wireNode(), 1)
		if err := remote.WriteMsg(rawMsg(eth.ReceiptsMsg, []byte{0x01})); err != nil {
			t.Fatal(err)
		}
		if err := waitErr(t, done); err == nil || !strings.Contains(err.Error(), "expected input list") {
			t.Fatalf("err = %v, want a decoding error", err)
		}
	})
	t.Run("unknown type", func(t *testing.T) {
		remote, done := connectEth69(t, wireNode(), 1)
		list := eth.NewReceiptList69(types.Receipts{{Type: 0x7f, Status: 1}})
		if err := p2p.Send(remote, eth.ReceiptsMsg, &eth.ReceiptsPacket[*eth.ReceiptList69]{
			RequestId: 1, List: []*eth.ReceiptList69{list}}); err != nil {
			t.Fatal(err)
		}
		if err := waitErr(t, done); !errors.Is(err, types.ErrTxTypeNotSupported) {
			t.Fatalf("err = %v, want %v", err, types.ErrTxTypeNotSupported)
		}
	})
}

// TestStatus69AnnouncesHead announces only the head block as the range.
func TestStatus69AnnouncesHead(t *testing.T) {
	n := wireNode()
	head := &types.Header{Number: big.NewInt(25_000_000), Time: 1_700_000_000}
	n.cfg.Head = func() *types.Header { return head }
	st := n.status69()
	if st.EarliestBlock != 25_000_000 || st.LatestBlock != 25_000_000 || st.LatestBlockHash != head.Hash() {
		t.Fatalf("range %d-%d %x, want only block 25000000 %x", st.EarliestBlock, st.LatestBlock, st.LatestBlockHash, head.Hash())
	}
}

func TestHandshake69RejectsUndecodableStatus(t *testing.T) {
	n := wireNode()
	local, remote := p2p.MsgPipe()
	defer remote.Close()
	done := make(chan error, 1)
	go func() { done <- n.handshake(local, eth.ETH69) }()
	go func() {
		if msg, err := remote.ReadMsg(); err == nil {
			msg.Discard()
		}
	}()
	if err := remote.WriteMsg(rawMsg(eth.StatusMsg, []byte{0x01})); err != nil {
		t.Fatal(err)
	}
	if err := waitErr(t, done); err == nil || !strings.Contains(err.Error(), "eth.StatusPacket69") {
		t.Fatalf("err = %v, want an eth/69 status decoding error", err)
	}
}

func codesReply() replyFunc {
	return snapReply(func(_, id uint64) (uint64, any) {
		return snap.ByteCodesMsg, &snap.ByteCodesPacket{ID: id, Codes: [][]byte{{0x60}}}
	})
}

// TestStatePeerRedialledAfterRestart dials a peer that served state, stops,
// and starts again with the same data directory. Discovery knows no peers, so
// only the remembered address can bring the connection back.
func TestStatePeerRedialledAfterRestart(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	status := wireNode().status()
	reply := codesReply()
	srv := &p2p.Server{Config: p2p.Config{
		PrivateKey: key, MaxPeers: 5, NoDiscovery: true, ListenAddr: "127.0.0.1:0", Name: "state-peer",
		Protocols: []p2p.Protocol{
			{Name: eth.ProtocolName, Version: eth.ETH68, Length: 17, Run: func(_ *p2p.Peer, rw p2p.MsgReadWriter) error {
				if err := remoteHandshake(rw, status); err != nil {
					return err
				}
				serve(rw, func(p2p.Msg) (uint64, any) { return 0, nil })
				return p2p.DiscQuitting
			}},
			{Name: snap.ProtocolName, Version: snap.SNAP1, Length: 8, Run: func(_ *p2p.Peer, rw p2p.MsgReadWriter) error {
				serve(rw, reply)
				return p2p.DiscQuitting
			}},
		},
	}}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Stop)

	dir := t.TempDir()
	start := func() *Node {
		n, err := New(newConfig(dir))
		if err != nil {
			t.Fatal(err)
		}
		n.srv.BootstrapNodes = nil
		if err := n.Start(); err != nil {
			t.Fatal(err)
		}
		return n
	}
	connected := func(n *Node) func() bool {
		return func() bool {
			n.mu.RLock()
			defer n.mu.RUnlock()
			pp := n.peers[srv.Self().ID().String()]
			return pp != nil && pp.rw(false) != nil && pp.rw(true) != nil
		}
	}

	first := start()
	stopped := false
	defer func() {
		if !stopped {
			first.Stop()
		}
	}()
	first.srv.AddPeer(srv.Self())
	waitFor(t, "first connection", connected(first))
	for i := 0; i < 2; i++ { // the second answer adds no second entry
		if _, err := first.ByteCodes(fetchCtx(t), []common.Hash{{1}}); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "good-peers.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(data)); got != srv.Self().URLv4() {
		t.Fatalf("good-peers.txt = %q, want %q", got, srv.Self().URLv4())
	}
	first.Stop()
	stopped = true

	second := start()
	defer second.Stop()
	waitFor(t, "connection after restart", connected(second))
}

// TestPeerWithoutAddressNotRemembered serves state over a connection with no
// network address to dial later.
func TestPeerWithoutAddressNotRemembered(t *testing.T) {
	n := wireNode()
	n.good = loadGoodPeers("")
	connectPeer(t, n, 1, true, nil, codesReply())
	if _, err := n.ByteCodes(fetchCtx(t), []common.Hash{{1}}); err != nil {
		t.Fatal(err)
	}
	if got := n.good.nodes(); len(got) != 0 {
		t.Fatalf("remembered %v, want none", got)
	}
}

// TestGoodPeersWithoutFile keeps peers in memory and writes no file.
func TestGoodPeersWithoutFile(t *testing.T) {
	g := loadGoodPeers("")
	if !g.add(testEnode(t, 30303)) || len(g.nodes()) != 1 {
		t.Fatalf("nodes = %v, want the added peer", g.nodes())
	}
	// With no file name, the temporary file would be ".tmp".
	if _, err := os.Stat(".tmp"); !os.IsNotExist(err) {
		t.Fatalf("stat .tmp: %v, want no file", err)
	}
}
