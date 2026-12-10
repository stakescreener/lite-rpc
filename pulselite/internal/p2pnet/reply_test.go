package p2pnet

import (
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/eth/protocols/snap"
	"github.com/ethereum/go-ethereum/rlp"
)

// replyKind is a reply message the node reads from peers.
type replyKind struct {
	snap    bool
	version uint
	code    uint64
	// encode writes a delivered value back as the message it came from.
	encode func(id uint64, v any) ([]byte, error)
}

var replyKinds = []replyKind{
	{false, eth.ETH68, eth.BlockHeadersMsg, func(id uint64, v any) ([]byte, error) {
		return rlp.EncodeToBytes(&eth.BlockHeadersPacket{RequestId: id, BlockHeadersRequest: v.([]*types.Header)})
	}},
	{false, eth.ETH68, eth.BlockBodiesMsg, func(id uint64, v any) ([]byte, error) {
		return rlp.EncodeToBytes(&eth.BlockBodiesPacket{RequestId: id, BlockBodiesResponse: v.([]*eth.BlockBody)})
	}},
	{false, eth.ETH68, eth.ReceiptsMsg, func(id uint64, v any) ([]byte, error) {
		return rlp.EncodeToBytes(&struct {
			RequestId uint64
			List      []types.Receipts
		}{id, v.([]types.Receipts)})
	}},
	{false, eth.ETH69, eth.ReceiptsMsg, nil}, // converted on delivery: checked in receipts69RoundTrip
	{true, 0, snap.AccountRangeMsg, func(_ uint64, v any) ([]byte, error) { return rlp.EncodeToBytes(v) }},
	{true, 0, snap.StorageRangesMsg, func(_ uint64, v any) ([]byte, error) { return rlp.EncodeToBytes(v) }},
	{true, 0, snap.ByteCodesMsg, func(_ uint64, v any) ([]byte, error) { return rlp.EncodeToBytes(v) }},
	{true, 0, snap.TrieNodesMsg, func(_ uint64, v any) ([]byte, error) { return rlp.EncodeToBytes(v) }},
}

// handleReply runs the node's handler for a reply of kind k with payload,
// with a request waiting for it. It returns the delivered value, if any.
func handleReply(k replyKind, payload []byte) (any, bool, error) {
	n := &Node{pending: make(map[uint64]*pendingReq)} // replies need no chain
	pp := &peer{id: "fuzz"}
	pp.ethVer.Store(uint32(k.version))
	var head struct {
		ID   uint64
		Rest []rlp.RawValue `rlp:"tail"`
	}
	rlp.DecodeBytes(payload, &head)
	ch := make(chan response, 1)
	n.pending[head.ID] = &pendingReq{peer: pp.id, snapProto: k.snap, code: k.code, ch: ch}
	var err error
	if k.snap {
		err = n.handleSnap(pp, nil, rawMsg(k.code, payload))
	} else {
		err = n.handleEth(pp, nil, rawMsg(k.code, payload), k.version)
	}
	select {
	case r := <-ch:
		return r.v, true, err
	default:
		return nil, false, err
	}
}
