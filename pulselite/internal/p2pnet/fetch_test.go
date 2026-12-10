package p2pnet

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/eth/protocols/snap"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/pulsechainlite/pulselite/internal/testutil"
)

func headersReply(serve func(req *eth.GetBlockHeadersRequest) []*types.Header) replyFunc {
	return func(msg p2p.Msg) (uint64, any) {
		var req eth.GetBlockHeadersPacket
		if msg.Code != eth.GetBlockHeadersMsg || msg.Decode(&req) != nil {
			return 0, nil
		}
		return eth.BlockHeadersMsg, &eth.BlockHeadersPacket{RequestId: req.RequestId, BlockHeadersRequest: serve(req.GetBlockHeadersRequest)}
	}
}

func bodiesReply(serve func(hashes []common.Hash) []*eth.BlockBody) replyFunc {
	return func(msg p2p.Msg) (uint64, any) {
		var req eth.GetBlockBodiesPacket
		if msg.Code != eth.GetBlockBodiesMsg || msg.Decode(&req) != nil {
			return 0, nil
		}
		return eth.BlockBodiesMsg, &eth.BlockBodiesPacket{RequestId: req.RequestId, BlockBodiesResponse: serve(req.GetBlockBodiesRequest)}
	}
}

func receiptsReply(serve func(hashes []common.Hash) []types.Receipts) replyFunc {
	return func(msg p2p.Msg) (uint64, any) {
		var req eth.GetReceiptsPacket
		if msg.Code != eth.GetReceiptsMsg || msg.Decode(&req) != nil {
			return 0, nil
		}
		return eth.ReceiptsMsg, &struct {
			RequestId uint64
			List      []types.Receipts
		}{req.RequestId, serve(req.GetReceiptsRequest)}
	}
}

// snapReply answers every snap request with the packet serve builds for
// its message code and request ID (nil: no answer).
func snapReply(serve func(code, id uint64) (uint64, any)) replyFunc {
	return func(msg p2p.Msg) (uint64, any) {
		var req struct {
			ID   uint64
			Rest []rlp.RawValue `rlp:"tail"`
		}
		if msg.Decode(&req) != nil {
			return 0, nil
		}
		return serve(msg.Code, req.ID)
	}
}

func newStack() *trie.StackTrie { return trie.NewStackTrie(nil) }

func body(b *types.Block) *eth.BlockBody {
	return &eth.BlockBody{Transactions: b.Transactions(), Uncles: b.Uncles(), Withdrawals: b.Withdrawals()}
}

func bodiesOf(tc *testutil.Chain) func([]common.Hash) []*eth.BlockBody {
	return func(hashes []common.Hash) []*eth.BlockBody {
		var out []*eth.BlockBody
		for _, h := range hashes {
			for _, b := range tc.Blocks {
				if b.Hash() == h {
					out = append(out, body(b))
				}
			}
		}
		return out
	}
}

func receiptsOf(tc *testutil.Chain) func([]common.Hash) []types.Receipts {
	return func(hashes []common.Hash) []types.Receipts {
		var out []types.Receipts
		for _, h := range hashes {
			for i, b := range tc.Blocks {
				if b.Hash() == h {
					out = append(out, tc.Receipts[i])
				}
			}
		}
		return out
	}
}

func fetchCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func wantErr(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %s", err, want)
	}
}

func TestHeaderByHash(t *testing.T) {
	tc := testutil.NewChain(3)
	n := wireNode()
	w := connectPeer(t, n, 1, false, headersReply(func(req *eth.GetBlockHeadersRequest) []*types.Header {
		if h := tc.Header(req.Origin.Hash); h != nil {
			return []*types.Header{h}
		}
		return []*types.Header{tc.Blocks[0].Header()} // a header with another hash
	}), nil)
	want := tc.Blocks[1].Header()
	got, err := n.HeaderByHash(fetchCtx(t), want.Hash())
	if err != nil {
		t.Fatal(err)
	}
	if got.Hash() != want.Hash() {
		t.Fatalf("header = %x, want %x", got.Hash(), want.Hash())
	}

	unknown := common.Hash{0xaa}
	_, err = n.HeaderByHash(fetchCtx(t), unknown)
	wantErr(t, err, fmt.Sprintf("header %x: peer %s: header hash mismatch", unknown, w.shortID()))
}

func TestHeadersByHashBackend(t *testing.T) {
	tc := testutil.NewChain(3)
	b := &Backend{Node: &fakePeer{c: tc}}
	hashes := []common.Hash{tc.Blocks[2].Hash(), tc.Blocks[0].Hash()}
	hs, err := b.HeadersByHash(context.Background(), hashes)
	if err != nil {
		t.Fatal(err)
	}
	if len(hs) != 2 || hs[0].Hash() != hashes[0] || hs[1].Hash() != hashes[1] {
		t.Fatal("headers not returned in request order")
	}
	_, err = b.HeadersByHash(context.Background(), []common.Hash{hashes[0], {0xaa}})
	wantErr(t, err, "unknown header")
}

func TestHeadersDescending(t *testing.T) {
	h3 := &types.Header{Number: big.NewInt(3)}
	h4 := &types.Header{Number: big.NewInt(4), ParentHash: h3.Hash()}
	h5 := &types.Header{Number: big.NewInt(5), ParentHash: h4.Hash()}
	unlinked := &types.Header{Number: big.NewInt(4), Extra: []byte("fork")}
	var serve atomic.Value
	n := wireNode()
	w := connectPeer(t, n, 1, false, headersReply(func(req *eth.GetBlockHeadersRequest) []*types.Header {
		return serve.Load().([]*types.Header)
	}), nil)

	serve.Store([]*types.Header{h5, h4, h3})
	hs, err := n.HeadersDescending(fetchCtx(t), 5, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(hs) != 3 || hs[0].Hash() != h5.Hash() || hs[2].Hash() != h3.Hash() {
		t.Fatalf("got %d headers", len(hs))
	}

	serve.Store([]*types.Header{h5, h3})
	_, err = n.HeadersDescending(fetchCtx(t), 5, 3)
	wantErr(t, err, fmt.Sprintf("peer %s: unexpected header number", w.shortID()))

	serve.Store([]*types.Header{h5, unlinked})
	_, err = n.HeadersDescending(fetchCtx(t), 5, 2)
	wantErr(t, err, fmt.Sprintf("peer %s: headers do not link", w.shortID()))

	serve.Store([]*types.Header{})
	_, err = n.HeadersDescending(fetchCtx(t), 5, 2)
	wantErr(t, err, fmt.Sprintf("peer %s: empty response", w.shortID()))
}

func TestBodyVerifiedAgainstHeader(t *testing.T) {
	tc := testutil.NewChain(2)
	withdrawals, plain := tc.Blocks[0], tc.Blocks[1] // even blocks carry withdrawals
	if len(withdrawals.Withdrawals()) == 0 || len(plain.Withdrawals()) != 0 || len(plain.Transactions()) == 0 {
		t.Fatal("unexpected test chain shape")
	}
	var serve atomic.Value
	n := wireNode()
	w := connectPeer(t, n, 1, false, bodiesReply(func([]common.Hash) []*eth.BlockBody {
		return []*eth.BlockBody{serve.Load().(*eth.BlockBody)}
	}), nil)

	serve.Store(body(withdrawals))
	got, err := n.Body(fetchCtx(t), withdrawals.Header())
	if err != nil {
		t.Fatal(err)
	}
	if types.DeriveSha(types.Transactions(got.Transactions), newStack()) != withdrawals.TxHash() ||
		len(got.Withdrawals) != len(withdrawals.Withdrawals()) {
		t.Fatal("body does not match the block")
	}

	// A block without withdrawals still gets a non-nil empty list.
	serve.Store(&eth.BlockBody{Transactions: plain.Transactions()})
	got, err = n.Body(fetchCtx(t), plain.Header())
	if err != nil {
		t.Fatal(err)
	}
	if got.Withdrawals == nil || len(got.Withdrawals) != 0 {
		t.Fatalf("withdrawals = %v, want empty list", got.Withdrawals)
	}

	cases := []struct {
		name string
		body *eth.BlockBody
		want string
	}{
		{"other transactions", &eth.BlockBody{Transactions: plain.Transactions()}, "transactions root mismatch"},
		{"added uncle", &eth.BlockBody{Transactions: withdrawals.Transactions(), Uncles: []*types.Header{plain.Header()},
			Withdrawals: withdrawals.Withdrawals()}, "uncle hash mismatch"},
		{"missing withdrawals", &eth.BlockBody{Transactions: withdrawals.Transactions()}, "withdrawals root mismatch"},
	}
	for _, c := range cases {
		serve.Store(c.body)
		_, err := n.Body(fetchCtx(t), withdrawals.Header())
		if want := fmt.Sprintf("peer %s: %s", w.shortID(), c.want); err == nil || err.Error() != want {
			t.Errorf("%s: err = %v, want %s", c.name, err, want)
		}
	}
}

func TestBlockReceiptsVerifiedAgainstHeader(t *testing.T) {
	tc := testutil.NewChain(3)
	var swap atomic.Bool
	n := wireNode()
	w := connectPeer(t, n, 1, false, receiptsReply(func(hashes []common.Hash) []types.Receipts {
		if swap.Load() {
			return []types.Receipts{tc.Receipts[2]} // block 2 creates a contract: other receipts
		}
		return receiptsOf(tc)(hashes)
	}), nil)
	h := tc.Blocks[0].Header()
	rs, err := n.BlockReceipts(fetchCtx(t), h)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != len(tc.Receipts[0]) || rs[0].CumulativeGasUsed != tc.Receipts[0][0].CumulativeGasUsed {
		t.Fatal("receipts do not match the block")
	}
	swap.Store(true)
	_, err = n.BlockReceipts(fetchCtx(t), h)
	wantErr(t, err, fmt.Sprintf("peer %s: receipts root mismatch", w.shortID()))
}

func TestReceiptsBatchAcceptsVerifiedPrefix(t *testing.T) {
	tc := testutil.NewChain(3)
	var requests atomic.Int32
	n := wireNode()
	connectPeer(t, n, 1, false, receiptsReply(func(hashes []common.Hash) []types.Receipts {
		requests.Add(1)
		return receiptsOf(tc)(hashes[:1]) // size-capped: one block per answer
	}), nil)
	hs := []*types.Header{tc.Blocks[0].Header(), tc.Blocks[1].Header(), tc.Blocks[2].Header()}
	got, err := n.ReceiptsBatch(fetchCtx(t), hs)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || requests.Load() != 3 {
		t.Fatalf("got %d receipt lists in %d requests, want 3 in 3", len(got), requests.Load())
	}
	for i := range got {
		if types.DeriveSha(got[i], newStack()) != hs[i].ReceiptHash {
			t.Fatalf("receipts %d do not match their header", i)
		}
	}
}

func TestReceiptsBatchRejectsBadLists(t *testing.T) {
	tc := testutil.NewChain(3)
	var serve atomic.Value
	n := wireNode()
	w := connectPeer(t, n, 1, false, receiptsReply(func([]common.Hash) []types.Receipts {
		return serve.Load().([]types.Receipts)
	}), nil)
	hs := []*types.Header{tc.Blocks[0].Header(), tc.Blocks[1].Header()}

	serve.Store([]types.Receipts{tc.Receipts[0], tc.Receipts[1], tc.Receipts[2]})
	_, err := n.ReceiptsBatch(fetchCtx(t), hs)
	wantErr(t, err, fmt.Sprintf("peer %s: too many receipt lists", w.shortID()))

	serve.Store([]types.Receipts{tc.Receipts[2]})
	_, err = n.ReceiptsBatch(fetchCtx(t), hs)
	wantErr(t, err, fmt.Sprintf("peer %s: receipts root mismatch", w.shortID()))

	serve.Store([]types.Receipts{})
	_, err = n.ReceiptsBatch(fetchCtx(t), hs)
	wantErr(t, err, fmt.Sprintf("peer %s: empty response", w.shortID()))
}

func TestBodiesBatchAcceptsVerifiedPrefix(t *testing.T) {
	tc := testutil.NewChain(3)
	var requests atomic.Int32
	n := wireNode()
	connectPeer(t, n, 1, false, bodiesReply(func(hashes []common.Hash) []*eth.BlockBody {
		requests.Add(1)
		return bodiesOf(tc)(hashes[:1])
	}), nil)
	hs := []*types.Header{tc.Blocks[0].Header(), tc.Blocks[1].Header(), tc.Blocks[2].Header()}
	got, err := n.BodiesBatch(fetchCtx(t), hs)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || requests.Load() != 3 {
		t.Fatalf("got %d bodies in %d requests, want 3 in 3", len(got), requests.Load())
	}
	for i, b := range got {
		if types.DeriveSha(types.Transactions(b.Transactions), newStack()) != hs[i].TxHash {
			t.Fatalf("body %d does not match its header", i)
		}
	}
}

func TestBodiesBatchRejectsBadBodies(t *testing.T) {
	tc := testutil.NewChain(3)
	var serve atomic.Value
	n := wireNode()
	w := connectPeer(t, n, 1, false, bodiesReply(func([]common.Hash) []*eth.BlockBody {
		return serve.Load().([]*eth.BlockBody)
	}), nil)
	hs := []*types.Header{tc.Blocks[0].Header(), tc.Blocks[1].Header()}

	serve.Store([]*eth.BlockBody{body(tc.Blocks[0]), body(tc.Blocks[1]), body(tc.Blocks[2])})
	_, err := n.BodiesBatch(fetchCtx(t), hs)
	wantErr(t, err, fmt.Sprintf("peer %s: too many bodies", w.shortID()))

	serve.Store([]*eth.BlockBody{body(tc.Blocks[1])})
	_, err = n.BodiesBatch(fetchCtx(t), hs)
	wantErr(t, err, fmt.Sprintf("peer %s: transactions root mismatch", w.shortID()))
}

func TestSnapFetchesOverWire(t *testing.T) {
	bytecode := []byte{0x60, 0x00}
	node := []byte{0xc2, 0x01, 0x02}
	slot := &snap.StorageData{Hash: common.Hash{3}, Body: []byte{0x05}}
	var empty atomic.Bool
	n := wireNode()
	w := connectPeer(t, n, 1, true, nil, snapReply(func(code, id uint64) (uint64, any) {
		e := empty.Load()
		switch code {
		case snap.GetStorageRangesMsg:
			if e {
				return snap.StorageRangesMsg, &snap.StorageRangesPacket{ID: id}
			}
			return snap.StorageRangesMsg, &snap.StorageRangesPacket{ID: id, Slots: [][]*snap.StorageData{{slot}}, Proof: [][]byte{node}}
		case snap.GetByteCodesMsg:
			if e {
				return snap.ByteCodesMsg, &snap.ByteCodesPacket{ID: id}
			}
			return snap.ByteCodesMsg, &snap.ByteCodesPacket{ID: id, Codes: [][]byte{bytecode}}
		case snap.GetTrieNodesMsg:
			if e {
				return snap.TrieNodesMsg, &snap.TrieNodesPacket{ID: id}
			}
			return snap.TrieNodesMsg, &snap.TrieNodesPacket{ID: id, Nodes: [][]byte{node}}
		}
		return 0, nil
	}))
	ctx := fetchCtx(t)

	sr, err := n.StorageRange(ctx, common.Hash{1}, common.Hash{2}, common.Hash{3})
	if err != nil {
		t.Fatal(err)
	}
	if len(sr.Slots) != 1 || sr.Slots[0][0].Hash != slot.Hash || string(sr.Proof[0]) != string(node) {
		t.Fatalf("storage range = %+v", sr)
	}
	codes, err := n.ByteCodes(ctx, []common.Hash{{4}})
	if err != nil {
		t.Fatal(err)
	}
	if len(codes) != 1 || string(codes[0]) != string(bytecode) {
		t.Fatalf("codes = %x", codes)
	}
	nodes, err := n.TrieNodes(ctx, common.Hash{1}, []snap.TrieNodePathSet{{{0}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || string(nodes[0]) != string(node) {
		t.Fatalf("nodes = %x", nodes)
	}

	empty.Store(true)
	want := fmt.Sprintf("peer %s: empty response", w.shortID())
	_, err = n.StorageRange(ctx, common.Hash{1}, common.Hash{2}, common.Hash{3})
	wantErr(t, err, want)
	_, err = n.ByteCodes(ctx, []common.Hash{{4}})
	wantErr(t, err, want)
	_, err = n.TrieNodes(ctx, common.Hash{1}, []snap.TrieNodePathSet{{{0}}})
	wantErr(t, err, want)
}

func TestRetryAfterEveryPeerFailed(t *testing.T) {
	tc := testutil.NewChain(1)
	h := tc.Blocks[0].Header()
	var requests atomic.Int32
	n := wireNode()
	connectPeer(t, n, 1, false, headersReply(func(*eth.GetBlockHeadersRequest) []*types.Header {
		if requests.Add(1) == 1 {
			return nil // the peer has not imported the block yet
		}
		return []*types.Header{h}
	}), nil)
	got, err := n.HeaderByHash(fetchCtx(t), h.Hash())
	if err != nil {
		t.Fatal(err)
	}
	if got.Hash() != h.Hash() || requests.Load() != 2 {
		t.Fatalf("header %x after %d requests, want %x after 2", got.Hash(), requests.Load(), h.Hash())
	}
}

func TestHedgedRequestToNextPeer(t *testing.T) {
	n := wireNode()
	good := &snap.AccountRangePacket{Proof: [][]byte{{0x01}}}
	var slowAsked atomic.Int32
	slow := connectPeer(t, n, 1, true, nil, snapReply(func(_, _ uint64) (uint64, any) {
		slowAsked.Add(1)
		return 0, nil // never answers
	}))
	fast := connectPeer(t, n, 2, true, nil, snapReply(func(_, id uint64) (uint64, any) {
		return snap.AccountRangeMsg, &snap.AccountRangePacket{ID: id, Proof: good.Proof}
	}))
	// The slow peer ranks first, so the fast one only gets the hedge.
	n.mu.RLock()
	sp, fp := n.peers[slow.id], n.peers[fast.id]
	n.mu.RUnlock()
	sp.latency.Store(1)
	fp.latency.Store(1000)

	start := time.Now()
	res, err := n.AccountRange(fetchCtx(t), common.Hash{1}, common.Hash{2})
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < snapHedge {
		t.Fatalf("answered after %v, before the %v hedge", d, snapHedge)
	}
	if len(res.Proof) != 1 || res.Proof[0][0] != 0x01 {
		t.Fatalf("result = %+v", res)
	}
	if slowAsked.Load() != 1 {
		t.Fatalf("slow peer asked %d times, want 1", slowAsked.Load())
	}
	if sp.strikes.Load() != 1 || fp.strikes.Load() != 0 {
		t.Fatalf("strikes slow=%d fast=%d, want 1, 0", sp.strikes.Load(), fp.strikes.Load())
	}
	if fp.served.Load() == 0 || sp.served.Load() != 0 {
		t.Fatal("served time not recorded for the answering peer only")
	}
}

func TestBroadcastTxToAtMostEightPeers(t *testing.T) {
	n := wireNode()
	if got := n.BroadcastTx(types.NewTx(&types.LegacyTx{})); got != 0 {
		t.Fatalf("sent to %d peers without any connected", got)
	}
	tx := types.NewTx(&types.LegacyTx{Nonce: 7, Gas: 21000})
	var received atomic.Int32
	for i := 0; i < 9; i++ {
		connectPeerOn(t, n, byte(i+1), true, eth.ETH69, func(msg p2p.Msg) (uint64, any) {
			var txs types.Transactions
			if msg.Code == eth.TransactionsMsg && msg.Decode(&txs) == nil && len(txs) == 1 && txs[0].Hash() == tx.Hash() {
				received.Add(1)
			}
			return 0, nil
		}, nil)
	}
	if got := n.BroadcastTx(tx); got != 8 {
		t.Fatalf("sent to %d peers, want 8", got)
	}
	waitFor(t, "transactions received", func() bool { return received.Load() == 8 })
}

func TestBroadcastTxSkipsClosedPeer(t *testing.T) {
	n := wireNode()
	w := connectPeer(t, n, 1, false, nil, nil)
	// The pipe is closed but the eth handler has not removed the peer yet.
	n.mu.RLock()
	pp := n.peers[w.id]
	n.mu.RUnlock()
	closed, _ := p2p.MsgPipe()
	closed.Close()
	pp.mu.Lock()
	pp.ethRW = closed
	pp.mu.Unlock()
	if got := n.BroadcastTx(types.NewTx(&types.LegacyTx{})); got != 0 {
		t.Fatalf("sent to %d peers, want 0", got)
	}
}

func TestRequestWithoutPeers(t *testing.T) {
	n := wireNode()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := n.HeadersDescending(ctx, 5, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want %v", err, context.Canceled)
	}
	start := time.Now()
	if _, err := n.HeadersDescending(context.Background(), 5, 1); err != ErrNoPeers {
		t.Fatalf("err = %v, want %v", err, ErrNoPeers)
	}
	if d := time.Since(start); d < 6*time.Second {
		t.Fatalf("gave up after %v, want three 2 s waits for a peer", d)
	}
}
