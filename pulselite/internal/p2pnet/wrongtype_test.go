package p2pnet

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/eth/protocols/snap"
)

// A response with the right code but the wrong type fails the request's check
// instead of reaching the caller.
func TestWrongResponseTypeRejected(t *testing.T) {
	for _, c := range []struct {
		name    string
		snap    bool
		code    uint64
		request func(context.Context, *Node) error
	}{
		{"storage", true, snap.StorageRangesMsg, func(ctx context.Context, n *Node) error {
			_, err := n.StorageRange(ctx, common.Hash{1}, common.Hash{2}, common.Hash{3})
			return err
		}},
		{"codes", true, snap.ByteCodesMsg, func(ctx context.Context, n *Node) error {
			_, err := n.ByteCodes(ctx, []common.Hash{{1}})
			return err
		}},
		{"trie nodes", true, snap.TrieNodesMsg, func(ctx context.Context, n *Node) error {
			_, err := n.TrieNodes(ctx, common.Hash{1}, []snap.TrieNodePathSet{{[]byte{0}}})
			return err
		}},
		{"headers", false, eth.BlockHeadersMsg, func(ctx context.Context, n *Node) error {
			_, err := n.Headers(ctx, &eth.GetBlockHeadersRequest{Amount: 1}, func([]*types.Header) error { return nil })
			return err
		}},
		{"bodies", false, eth.BlockBodiesMsg, func(ctx context.Context, n *Node) error {
			_, err := n.Bodies(ctx, []common.Hash{{1}}, func([]*eth.BlockBody) error { return nil })
			return err
		}},
		{"receipts", false, eth.ReceiptsMsg, func(ctx context.Context, n *Node) error {
			_, err := n.Receipts(ctx, []common.Hash{{1}}, func([]types.Receipts) error { return nil })
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			n, honest, rw, _ := bindingNode()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			errc := make(chan error, 1)
			go func() { errc <- c.request(ctx, n) }()
			n.deliver(honest, c.snap, c.code, rw.next(t), "not a response")
			waitFor(t, "the wrong type to be rejected", func() bool { return honest.fails.Load() > 0 })
			cancel()
			if err := waitErr(t, errc); err == nil {
				t.Fatal("request succeeded with a response of the wrong type")
			}
		})
	}
}
