package p2pnet

import (
	"bytes"
	"encoding/json"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/eth/protocols/snap"
	"github.com/ethereum/go-ethereum/rlp"
)

// savedBlock reads the block and receipts saved from rpc.pulsechain.com.
func savedBlock(f *testing.F) (*types.Header, *eth.BlockBody, types.Receipts, []hexutil.Bytes) {
	read := func(name string, v any) {
		data, err := os.ReadFile("../follow/testdata/" + name)
		if err != nil {
			f.Fatal(err)
		}
		var env struct{ Result json.RawMessage }
		if err := json.Unmarshal(data, &env); err != nil {
			f.Fatal(err)
		}
		if err := json.Unmarshal(env.Result, v); err != nil {
			f.Fatal(err)
		}
	}
	h := new(types.Header)
	read("block_369.json", h)
	var body struct {
		Transactions []*types.Transaction `json:"transactions"`
		Withdrawals  []*types.Withdrawal  `json:"withdrawals"`
	}
	read("block_369.json", &body)
	var rs types.Receipts
	read("receipts_369.json", &rs)
	var proof struct {
		AccountProof []hexutil.Bytes `json:"accountProof"`
	}
	data, _ := os.ReadFile("../verified/testdata/proof_369.json")
	var env struct{ Result json.RawMessage }
	json.Unmarshal(data, &env)
	json.Unmarshal(env.Result, &proof)
	return h, &eth.BlockBody{Transactions: body.Transactions, Withdrawals: body.Withdrawals}, rs, proof.AccountProof
}

func replySeeds(f *testing.F) [][]byte {
	h, body, rs, nodes := savedBlock(f)
	var proof [][]byte
	for _, n := range nodes {
		proof = append(proof, n)
	}
	acct, _ := rlp.EncodeToBytes(&types.SlimAccount{Nonce: 1, Balance: nil, Root: nil, CodeHash: nil})
	enc := func(v any) []byte {
		b, err := rlp.EncodeToBytes(v)
		if err != nil {
			f.Fatal(err)
		}
		return b
	}
	return [][]byte{
		enc(&eth.BlockHeadersPacket{RequestId: 1, BlockHeadersRequest: []*types.Header{h, h}}),
		enc(&eth.BlockBodiesPacket{RequestId: 2, BlockBodiesResponse: []*eth.BlockBody{body}}),
		enc(&struct {
			RequestId uint64
			List      []types.Receipts
		}{3, []types.Receipts{rs}}),
		enc(&eth.ReceiptsPacket[*eth.ReceiptList69]{RequestId: 4, List: []*eth.ReceiptList69{eth.NewReceiptList69(rs)}}),
		enc(&snap.AccountRangePacket{ID: 5, Accounts: []*snap.AccountData{{Hash: common.Hash{1}, Body: acct}}, Proof: proof}),
		enc(&snap.StorageRangesPacket{ID: 6, Slots: [][]*snap.StorageData{{{Hash: common.Hash{2}, Body: []byte{0x80}}}}, Proof: proof}),
		enc(&snap.ByteCodesPacket{ID: 7, Codes: [][]byte{{0x60, 0x00}, {}}}),
		enc(&snap.TrieNodesPacket{ID: 8, Nodes: proof}),
	}
}

// FuzzReplyDecoding: any reply a peer sends either fails to decode or is
// delivered, and what is delivered re-encodes to the message that was sent.
// Decoding is quick and allocates in proportion to the message.
func FuzzReplyDecoding(f *testing.F) {
	for i, s := range replySeeds(f) {
		f.Add(uint8(i), s)
		f.Add(uint8(i+1), s) // the wrong type
	}
	f.Fuzz(func(t *testing.T, kind uint8, payload []byte) {
		k := replyKinds[int(kind)%len(replyKinds)]
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		v, delivered, err := handleReply(k, payload)
		elapsed := time.Since(start)
		runtime.ReadMemStats(&after)
		if elapsed > 2*time.Second {
			t.Fatalf("%d-byte reply took %v", len(payload), elapsed)
		}
		if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 1<<20+64*uint64(len(payload)) {
			t.Fatalf("%d-byte reply allocated %d bytes", len(payload), alloc)
		}
		if err != nil {
			if delivered {
				t.Fatalf("delivered %v with error %v", v, err)
			}
			return
		}
		if !delivered {
			t.Fatalf("decoded reply %x not delivered", payload)
		}
		_, rest, _ := rlp.SplitList(payload)
		sent := payload[:len(payload)-len(rest)] // trailing bytes are not read
		if k.encode == nil {
			receipts69RoundTrip(t, payload)
			return
		}
		var head struct {
			ID   uint64
			Rest []rlp.RawValue `rlp:"tail"`
		}
		rlp.DecodeBytes(sent, &head)
		again, err := k.encode(head.ID, v)
		if err != nil {
			t.Fatalf("delivered %T does not encode: %v", v, err)
		}
		if !bytes.Equal(again, sent) {
			t.Fatalf("reply %x re-encodes to %x", sent, again)
		}
	})
}

// receipts69RoundTrip checks that an eth/69 receipts reply re-encodes to
// itself.
func receipts69RoundTrip(t *testing.T, payload []byte) {
	_, rest, _ := rlp.SplitList(payload)
	sent := payload[:len(payload)-len(rest)]
	var res eth.ReceiptsPacket[*eth.ReceiptList69]
	if err := rlp.DecodeBytes(sent, &res); err != nil {
		t.Fatalf("eth/69 receipts delivered but do not decode: %v", err)
	}
	again, err := rlp.EncodeToBytes(&res)
	if err != nil || !bytes.Equal(again, sent) {
		t.Fatalf("eth/69 receipts %x re-encode to %x, %v", sent, again, err)
	}
}
