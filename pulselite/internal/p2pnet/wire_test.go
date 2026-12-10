package p2pnet

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/forkid"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/eth/protocols/snap"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/params"
)

const wireNetworkID = 369

// pulseGenesis is built once: hashing the PulseChain genesis state is slow.
var pulseGenesis = sync.OnceValue(func() *types.Block { return core.DefaultPulseChainGenesisBlock().ToBlock() })

// wireNode returns a node that peers can be attached to over in-memory
// message pipes.
func wireNode() *Node {
	genesis := pulseGenesis()
	return &Node{
		cfg: Config{NetworkID: wireNetworkID, Chain: params.PulseChainConfig, Genesis: genesis,
			Head: func() *types.Header { return nil }},
		filter:  forkid.NewStaticFilter(params.PulseChainConfig, genesis),
		peers:   make(map[string]*peer),
		evicted: make(map[enode.ID]time.Time),
		pending: make(map[uint64]*pendingReq),
	}
}

// replyFunc answers one message the node sent to a remote peer. A nil
// packet sends no answer.
type replyFunc func(msg p2p.Msg) (code uint64, packet any)

// wirePeer is the remote end of in-memory eth/68 and snap/1 connections to
// a node, running the node's own protocol handlers on the local end.
type wirePeer struct {
	p        *p2p.Peer
	id       string
	eth      *p2p.MsgPipeRW
	snap     *p2p.MsgPipeRW
	ethDone  chan error
	snapDone chan error
}

// shortID is the peer ID prefix the node puts in request errors.
func (w *wirePeer) shortID() string { return shortID(w.id) }

func (w *wirePeer) close() {
	w.eth.Close()
	if w.snap != nil {
		w.snap.Close()
	}
}

// connectPeer attaches a peer that passes the status handshake. With
// ethReply or snapReply set, the remote answers the node's requests on that
// protocol; otherwise the test reads that end itself.
func connectPeer(t *testing.T, n *Node, id byte, withSnap bool, ethReply, snapReply replyFunc) *wirePeer {
	t.Helper()
	return connectPeerOn(t, n, id, withSnap, eth.ETH68, ethReply, snapReply)
}

// connectPeerOn is connectPeer on a given eth version.
func connectPeerOn(t *testing.T, n *Node, id byte, withSnap bool, version uint, ethReply, snapReply replyFunc) *wirePeer {
	t.Helper()
	caps := []p2p.Cap{{Name: eth.ProtocolName, Version: version}}
	if withSnap {
		caps = append(caps, p2p.Cap{Name: snap.ProtocolName, Version: snap.SNAP1})
	}
	p := p2p.NewPeer(enode.ID{id}, fmt.Sprintf("peer-%d", id), caps)
	w := &wirePeer{p: p, id: p.ID().String(), ethDone: make(chan error, 1), snapDone: make(chan error, 1)}
	if withSnap {
		local, remote := p2p.MsgPipe()
		w.snap = remote
		go func() { w.snapDone <- n.runSnap(p, local) }()
		if snapReply != nil {
			go serve(remote, snapReply)
		}
	}
	local, remote := p2p.MsgPipe()
	w.eth = remote
	go func() { w.ethDone <- n.runEth(p, local, version) }()
	t.Cleanup(w.close)
	var status any = n.status()
	if version == eth.ETH69 {
		status = n.status69()
	}
	if err := remoteHandshake(remote, status); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if ethReply != nil {
		go serve(remote, ethReply)
	}
	waitFor(t, "peer registered", func() bool {
		n.mu.RLock()
		defer n.mu.RUnlock()
		pp := n.peers[w.id]
		return pp != nil && pp.rw(false) != nil && (!withSnap || pp.rw(true) != nil)
	})
	return w
}

// remoteHandshake plays the remote side of the eth status exchange.
func remoteHandshake(rw p2p.MsgReadWriter, status any) error {
	errc := make(chan error, 1)
	go func() { errc <- p2p.Send(rw, eth.StatusMsg, status) }()
	msg, err := rw.ReadMsg()
	if err != nil {
		return err
	}
	if msg.Code != eth.StatusMsg {
		return fmt.Errorf("first message is not status (code %d)", msg.Code)
	}
	msg.Discard()
	return <-errc
}

// serve answers every message read from rw until the pipe closes.
func serve(rw p2p.MsgReadWriter, reply replyFunc) {
	for {
		msg, err := rw.ReadMsg()
		if err != nil {
			return
		}
		code, packet := reply(msg)
		msg.Discard()
		if packet != nil {
			if err := p2p.Send(rw, code, packet); err != nil {
				return
			}
		}
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func waitErr(t *testing.T, ch chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("protocol handler did not return")
		return nil
	}
}

func readMsg(t *testing.T, rw p2p.MsgReadWriter, code uint64, into any) {
	t.Helper()
	type result struct {
		msg p2p.Msg
		err error
	}
	ch := make(chan result, 1)
	go func() {
		msg, err := rw.ReadMsg()
		ch <- result{msg, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("read: %v", r.err)
		}
		defer r.msg.Discard()
		if r.msg.Code != code {
			t.Fatalf("message code = %d, want %d", r.msg.Code, code)
		}
		if err := r.msg.Decode(into); err != nil {
			t.Fatalf("decode: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no message with code %d", code)
	}
}

func rawMsg(code uint64, payload []byte) p2p.Msg {
	return p2p.Msg{Code: code, Size: uint32(len(payload)), Payload: bytes.NewReader(payload)}
}

func TestHandshakeChecksStatus(t *testing.T) {
	n := wireNode()
	good := n.status()
	other := *good
	other.NetworkID = 1
	badGenesis := *good
	badGenesis.Genesis = common.Hash{1}
	badFork := *good
	badFork.ForkID = forkid.ID{Hash: [4]byte{1, 2, 3, 4}}
	cases := []struct {
		name string
		send func(rw p2p.MsgReadWriter) error
		want error
	}{
		{"same chain", func(rw p2p.MsgReadWriter) error { return p2p.Send(rw, eth.StatusMsg, good) }, nil},
		{"other network", func(rw p2p.MsgReadWriter) error { return p2p.Send(rw, eth.StatusMsg, &other) },
			errors.New("network id 1")},
		{"other genesis", func(rw p2p.MsgReadWriter) error { return p2p.Send(rw, eth.StatusMsg, &badGenesis) },
			errors.New("genesis mismatch")},
		{"incompatible fork", func(rw p2p.MsgReadWriter) error { return p2p.Send(rw, eth.StatusMsg, &badFork) },
			forkid.ErrLocalIncompatibleOrStale},
		{"not a status", func(rw p2p.MsgReadWriter) error {
			return p2p.Send(rw, eth.GetBlockHeadersMsg, &eth.GetBlockHeadersPacket{RequestId: 1})
		}, fmt.Errorf("first message is not status (code %d)", eth.GetBlockHeadersMsg)},
		{"undecodable status", func(rw p2p.MsgReadWriter) error { return rw.WriteMsg(rawMsg(eth.StatusMsg, []byte{0x01})) },
			errors.New("invalid message: (code 0) (size 1) rlp: expected input list for eth.StatusPacket68")},
	}
	for _, c := range cases {
		local, remote := p2p.MsgPipe()
		errc := make(chan error, 1)
		go func() { errc <- n.handshake(local, eth.ETH68) }()
		go func() {
			msg, err := remote.ReadMsg()
			if err == nil {
				msg.Discard()
			}
		}()
		if err := c.send(remote); err != nil {
			t.Fatalf("%s: send: %v", c.name, err)
		}
		err := waitErr(t, errc)
		switch {
		case c.want == nil && err != nil:
			t.Errorf("%s: err = %v, want nil", c.name, err)
		case c.want != nil && (err == nil || err.Error() != c.want.Error()):
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
		remote.Close()
	}
}

func TestHandshakeFailsWhenPipeCloses(t *testing.T) {
	n := wireNode()
	local, remote := p2p.MsgPipe()
	remote.Close()
	if err := n.handshake(local, eth.ETH68); !errors.Is(err, p2p.ErrPipeClosed) {
		t.Fatalf("err = %v, want %v", err, p2p.ErrPipeClosed)
	}
}

func TestStatusAdvertisesHead(t *testing.T) {
	n := wireNode()
	if st := n.status(); st.Head != n.cfg.Genesis.Hash() || st.NetworkID != wireNetworkID ||
		st.Genesis != n.cfg.Genesis.Hash() || st.ProtocolVersion != eth.ETH68 {
		t.Fatalf("status without head = %+v", st)
	}
	head := &types.Header{Number: big.NewInt(25_000_000), Time: 1_700_000_000}
	n.cfg.Head = func() *types.Header { return head }
	st := n.status()
	if st.Head != head.Hash() {
		t.Fatalf("head = %x, want %x", st.Head, head.Hash())
	}
	if want := forkid.NewID(params.PulseChainConfig, n.cfg.Genesis, head.Number.Uint64(), head.Time); st.ForkID != want {
		t.Fatalf("fork id = %+v, want %+v", st.ForkID, want)
	}
}

func TestPeerRegisteredPerProtocol(t *testing.T) {
	n := wireNode()
	w := connectPeer(t, n, 1, true, nil, nil)
	if e, s := n.PeerCount(); e != 1 || s != 1 {
		t.Fatalf("PeerCount = %d, %d, want 1, 1", e, s)
	}
	w.snap.Close()
	if err := waitErr(t, w.snapDone); !errors.Is(err, p2p.ErrPipeClosed) {
		t.Fatalf("snap handler: %v", err)
	}
	if e, s := n.PeerCount(); e != 1 || s != 0 {
		t.Fatalf("after snap closed: PeerCount = %d, %d, want 1, 0", e, s)
	}
	if c := n.candidates(true); len(c) != 0 {
		t.Fatalf("peer without snap is a state candidate")
	}
	if c := n.candidates(false); len(c) != 1 {
		t.Fatalf("eth candidates = %d, want 1", len(c))
	}
	w.eth.Close()
	if err := waitErr(t, w.ethDone); !errors.Is(err, p2p.ErrPipeClosed) {
		t.Fatalf("eth handler: %v", err)
	}
	n.mu.RLock()
	left := len(n.peers)
	n.mu.RUnlock()
	if left != 0 {
		t.Fatalf("%d peers still listed after both protocols closed", left)
	}
}

func TestEvictedPeerRefused(t *testing.T) {
	n := wireNode()
	p := p2p.NewPeer(enode.ID{7}, "banned", nil)
	if !n.ban(p.ID(), evictBan) {
		t.Fatal("first ban reported the peer as banned already")
	}
	if n.ban(p.ID(), evictBan) {
		t.Fatal("second ban reported the peer as not banned")
	}
	local, _ := p2p.MsgPipe()
	if err := n.runEth(p, local, eth.ETH68); err != p2p.DiscUselessPeer {
		t.Fatalf("err = %v, want %v", err, p2p.DiscUselessPeer)
	}
}

func TestEthOnlyPeersLimited(t *testing.T) {
	n := wireNode()
	for i := 0; i < maxEthOnly; i++ {
		connectPeer(t, n, byte(i+1), false, nil, nil)
	}
	if got := n.ethOnlyPeers(); got != maxEthOnly {
		t.Fatalf("eth-only peers = %d, want %d", got, maxEthOnly)
	}

	p := p2p.NewPeer(enode.ID{100}, "eth-only", []p2p.Cap{{Name: eth.ProtocolName, Version: eth.ETH68}})
	local, remote := p2p.MsgPipe()
	defer remote.Close()
	errc := make(chan error, 1)
	go func() { errc <- n.runEth(p, local, eth.ETH68) }()
	if err := remoteHandshake(remote, n.status()); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if err := waitErr(t, errc); err != p2p.DiscUselessPeer {
		t.Fatalf("err = %v, want %v", err, p2p.DiscUselessPeer)
	}
	if !n.isEvicted(p.ID()) {
		t.Fatal("refused eth-only peer was not banned")
	}

	// A snap peer on eth/68 cannot serve state either: refused too.
	p68 := p2p.NewPeer(enode.ID{102}, "eth68-snap", []p2p.Cap{{Name: eth.ProtocolName, Version: eth.ETH68}, {Name: snap.ProtocolName, Version: snap.SNAP1}})
	local68, remote68 := p2p.MsgPipe()
	defer remote68.Close()
	go func() { errc <- n.runEth(p68, local68, eth.ETH68) }()
	if err := remoteHandshake(remote68, n.status()); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if err := waitErr(t, errc); err != p2p.DiscUselessPeer {
		t.Fatalf("eth/68 snap peer: err = %v, want %v", err, p2p.DiscUselessPeer)
	}

	// A peer that serves state (eth/69 and snap) is still accepted.
	connectPeerOn(t, n, 101, true, eth.ETH69, nil, nil)
	if e, s := n.PeerCount(); e != maxEthOnly+1 || s != 1 {
		t.Fatalf("PeerCount = %d, %d, want %d, 1", e, s, maxEthOnly+1)
	}
}

func TestServesHeadersFromWindow(t *testing.T) {
	n := wireNode()
	served := []*types.Header{{Number: big.NewInt(10)}, {Number: big.NewInt(11)}}
	var asked *eth.GetBlockHeadersRequest
	n.cfg.ServeHeaders = func(req *eth.GetBlockHeadersRequest) []*types.Header {
		asked = req
		return served
	}
	w := connectPeer(t, n, 1, false, nil, nil)
	req := &eth.GetBlockHeadersPacket{RequestId: 42, GetBlockHeadersRequest: &eth.GetBlockHeadersRequest{
		Origin: eth.HashOrNumber{Number: 10}, Amount: 2,
	}}
	if err := p2p.Send(w.eth, eth.GetBlockHeadersMsg, req); err != nil {
		t.Fatal(err)
	}
	var res eth.BlockHeadersPacket
	readMsg(t, w.eth, eth.BlockHeadersMsg, &res)
	if res.RequestId != 42 || len(res.BlockHeadersRequest) != 2 ||
		res.BlockHeadersRequest[0].Hash() != served[0].Hash() || res.BlockHeadersRequest[1].Hash() != served[1].Hash() {
		t.Fatalf("response = id %d, %d headers", res.RequestId, len(res.BlockHeadersRequest))
	}
	if asked == nil || asked.Origin.Number != 10 || asked.Amount != 2 {
		t.Fatalf("ServeHeaders got %+v", asked)
	}

	// Without a header source the node answers with no headers.
	n.cfg.ServeHeaders = nil
	req.RequestId = 43
	if err := p2p.Send(w.eth, eth.GetBlockHeadersMsg, req); err != nil {
		t.Fatal(err)
	}
	readMsg(t, w.eth, eth.BlockHeadersMsg, &res)
	if res.RequestId != 43 || len(res.BlockHeadersRequest) != 0 {
		t.Fatalf("response = id %d, %d headers, want id 43, none", res.RequestId, len(res.BlockHeadersRequest))
	}
}

func TestAnswersOtherRequestsEmpty(t *testing.T) {
	n := wireNode()
	w := connectPeer(t, n, 1, true, nil, nil)

	if err := p2p.Send(w.eth, eth.GetBlockBodiesMsg, &eth.GetBlockBodiesPacket{RequestId: 1, GetBlockBodiesRequest: []common.Hash{{1}}}); err != nil {
		t.Fatal(err)
	}
	var bodies eth.BlockBodiesPacket
	readMsg(t, w.eth, eth.BlockBodiesMsg, &bodies)
	if bodies.RequestId != 1 || len(bodies.BlockBodiesResponse) != 0 {
		t.Fatalf("bodies response = id %d, %d bodies", bodies.RequestId, len(bodies.BlockBodiesResponse))
	}

	if err := p2p.Send(w.eth, eth.GetReceiptsMsg, &eth.GetReceiptsPacket{RequestId: 2, GetReceiptsRequest: []common.Hash{{1}}}); err != nil {
		t.Fatal(err)
	}
	var receipts struct {
		RequestId uint64
		List      []types.Receipts
	}
	readMsg(t, w.eth, eth.ReceiptsMsg, &receipts)
	if receipts.RequestId != 2 || len(receipts.List) != 0 {
		t.Fatalf("receipts response = id %d, %d lists", receipts.RequestId, len(receipts.List))
	}

	if err := p2p.Send(w.eth, eth.GetPooledTransactionsMsg, &eth.GetPooledTransactionsPacket{RequestId: 3, GetPooledTransactionsRequest: []common.Hash{{1}}}); err != nil {
		t.Fatal(err)
	}
	var pooled eth.PooledTransactionsPacket
	readMsg(t, w.eth, eth.PooledTransactionsMsg, &pooled)
	if pooled.RequestId != 3 || len(pooled.PooledTransactionsResponse) != 0 {
		t.Fatalf("pooled response = id %d, %d txs", pooled.RequestId, len(pooled.PooledTransactionsResponse))
	}

	if err := p2p.Send(w.snap, snap.GetAccountRangeMsg, &snap.GetAccountRangePacket{ID: 4, Bytes: 100}); err != nil {
		t.Fatal(err)
	}
	var accounts snap.AccountRangePacket
	readMsg(t, w.snap, snap.AccountRangeMsg, &accounts)
	if accounts.ID != 4 || len(accounts.Accounts) != 0 || len(accounts.Proof) != 0 {
		t.Fatalf("account range response = %+v", accounts)
	}

	if err := p2p.Send(w.snap, snap.GetStorageRangesMsg, &snap.GetStorageRangesPacket{ID: 5, Accounts: []common.Hash{{1}}, Bytes: 100}); err != nil {
		t.Fatal(err)
	}
	var storage snap.StorageRangesPacket
	readMsg(t, w.snap, snap.StorageRangesMsg, &storage)
	if storage.ID != 5 || len(storage.Slots) != 0 || len(storage.Proof) != 0 {
		t.Fatalf("storage ranges response = %+v", storage)
	}

	if err := p2p.Send(w.snap, snap.GetByteCodesMsg, &snap.GetByteCodesPacket{ID: 6, Hashes: []common.Hash{{1}}, Bytes: 100}); err != nil {
		t.Fatal(err)
	}
	var codes snap.ByteCodesPacket
	readMsg(t, w.snap, snap.ByteCodesMsg, &codes)
	if codes.ID != 6 || len(codes.Codes) != 0 {
		t.Fatalf("bytecodes response = %+v", codes)
	}

	if err := p2p.Send(w.snap, snap.GetTrieNodesMsg, &snap.GetTrieNodesPacket{ID: 7, Paths: []snap.TrieNodePathSet{{{0}}}, Bytes: 100}); err != nil {
		t.Fatal(err)
	}
	var nodes snap.TrieNodesPacket
	readMsg(t, w.snap, snap.TrieNodesMsg, &nodes)
	if nodes.ID != 7 || len(nodes.Nodes) != 0 {
		t.Fatalf("trie nodes response = %+v", nodes)
	}
}

func TestAnnouncementsIgnored(t *testing.T) {
	n := wireNode()
	w := connectPeer(t, n, 1, true, nil, nil)
	if err := p2p.Send(w.eth, eth.NewBlockHashesMsg, eth.NewBlockHashesPacket{{Hash: common.Hash{1}, Number: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := p2p.Send(w.eth, eth.TransactionsMsg, types.Transactions{}); err != nil {
		t.Fatal(err)
	}
	if err := w.snap.WriteMsg(rawMsg(0x7f, []byte{0x01})); err != nil {
		t.Fatal(err)
	}
	// The peer is still connected and answered.
	if err := p2p.Send(w.eth, eth.GetBlockBodiesMsg, &eth.GetBlockBodiesPacket{RequestId: 9}); err != nil {
		t.Fatal(err)
	}
	var bodies eth.BlockBodiesPacket
	readMsg(t, w.eth, eth.BlockBodiesMsg, &bodies)
	if bodies.RequestId != 9 {
		t.Fatalf("request id = %d, want 9", bodies.RequestId)
	}
	if e, s := n.PeerCount(); e != 1 || s != 1 {
		t.Fatalf("PeerCount = %d, %d, want 1, 1", e, s)
	}
}

func TestSecondStatusDisconnects(t *testing.T) {
	n := wireNode()
	w := connectPeer(t, n, 1, false, nil, nil)
	if err := p2p.Send(w.eth, eth.StatusMsg, n.status()); err != nil {
		t.Fatal(err)
	}
	if err := waitErr(t, w.ethDone); err == nil || err.Error() != "unexpected status message" {
		t.Fatalf("err = %v, want unexpected status message", err)
	}
}

func TestMalformedMessageDisconnects(t *testing.T) {
	cases := []struct {
		snapProto bool
		code      uint64
		want      string
	}{
		{false, eth.BlockHeadersMsg, "invalid message: (code 4) (size 1) rlp: expected input list for eth.BlockHeadersPacket"},
		{false, eth.BlockBodiesMsg, "invalid message: (code 6) (size 1) rlp: expected input list for eth.BlockBodiesPacket"},
		{false, eth.ReceiptsMsg, "invalid message: (code 10) (size 1) rlp: expected input list for struct { RequestId uint64; List []types.Receipts }"},
		{false, eth.GetBlockHeadersMsg, "invalid message: (code 3) (size 1) rlp: expected input list for eth.GetBlockHeadersPacket"},
		{false, eth.GetBlockBodiesMsg, "invalid message: (code 5) (size 1) rlp: expected input list for eth.GetBlockBodiesPacket"},
		{false, eth.GetReceiptsMsg, "invalid message: (code f) (size 1) rlp: expected input list for eth.GetReceiptsPacket"},
		{false, eth.GetPooledTransactionsMsg, "invalid message: (code 9) (size 1) rlp: expected input list for eth.GetPooledTransactionsPacket"},
		{true, snap.AccountRangeMsg, "invalid message: (code 1) (size 1) rlp: expected input list for snap.AccountRangePacket"},
		{true, snap.StorageRangesMsg, "invalid message: (code 3) (size 1) rlp: expected input list for snap.StorageRangesPacket"},
		{true, snap.ByteCodesMsg, "invalid message: (code 5) (size 1) rlp: expected input list for snap.ByteCodesPacket"},
		{true, snap.TrieNodesMsg, "invalid message: (code 7) (size 1) rlp: expected input list for snap.TrieNodesPacket"},
		{true, snap.GetAccountRangeMsg, "invalid message: (code 0) (size 1) rlp: expected input list for snap.GetAccountRangePacket"},
		{true, snap.GetStorageRangesMsg, "invalid message: (code 2) (size 1) rlp: expected input list for snap.GetStorageRangesPacket"},
		{true, snap.GetByteCodesMsg, "invalid message: (code 4) (size 1) rlp: expected input list for snap.GetByteCodesPacket"},
		{true, snap.GetTrieNodesMsg, "invalid message: (code 6) (size 1) rlp: expected input list for snap.GetTrieNodesPacket"},
	}
	for i, c := range cases {
		n := wireNode()
		w := connectPeer(t, n, byte(i+1), true, nil, nil)
		rw, done := w.eth, w.ethDone
		if c.snapProto {
			rw, done = w.snap, w.snapDone
		}
		if err := rw.WriteMsg(rawMsg(c.code, []byte{0x01})); err != nil {
			t.Fatal(err)
		}
		if err := waitErr(t, done); err == nil || err.Error() != c.want {
			t.Errorf("snap=%v code %d: err = %v, want %s", c.snapProto, c.code, err, c.want)
		}
	}
}
