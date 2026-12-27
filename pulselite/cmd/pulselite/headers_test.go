package main

import (
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/params"
	"github.com/pulsechainlite/pulselite/internal/chain"
	"github.com/pulsechainlite/pulselite/internal/verified"
)

// TestServeHeaders answers header requests by hash and by number, in both
// directions, and stops at the ends of the window.
func TestServeHeaders(t *testing.T) {
	ch, err := chain.Open("", params.PulseChainConfig, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()
	const blocks = 1100 // more than one answer holds
	hashes := make([]common.Hash, blocks)
	var parent common.Hash
	for i := range hashes {
		h := &types.Header{Number: big.NewInt(int64(i)), ParentHash: parent, Difficulty: new(big.Int)}
		ch.AddHeader(h)
		parent = h.Hash()
		hashes[i] = parent
	}
	if _, err := ch.SetHead(parent); err != nil {
		t.Fatal(err)
	}
	byNumber := func(n uint64) eth.HashOrNumber { return eth.HashOrNumber{Number: n} }
	for _, tc := range []struct {
		name string
		req  eth.GetBlockHeadersRequest
		want []uint64
	}{
		{"by hash", eth.GetBlockHeadersRequest{Origin: eth.HashOrNumber{Hash: hashes[5]}, Amount: 2}, []uint64{5, 6}},
		{"by number", eth.GetBlockHeadersRequest{Origin: byNumber(5), Amount: 1}, []uint64{5}},
		{"skip", eth.GetBlockHeadersRequest{Origin: byNumber(5), Amount: 3, Skip: 2}, []uint64{5, 8, 11}},
		{"reverse", eth.GetBlockHeadersRequest{Origin: byNumber(5), Amount: 3, Skip: 1, Reverse: true}, []uint64{5, 3, 1}},
		{"reverse past genesis", eth.GetBlockHeadersRequest{Origin: byNumber(1), Amount: 5, Reverse: true}, []uint64{1, 0}},
		{"past the head", eth.GetBlockHeadersRequest{Origin: byNumber(blocks - 2), Amount: 5}, []uint64{blocks - 2, blocks - 1}},
		{"unknown hash", eth.GetBlockHeadersRequest{Origin: eth.HashOrNumber{Hash: common.Hash{1}}, Amount: 1}, nil},
		{"unknown number", eth.GetBlockHeadersRequest{Origin: byNumber(blocks), Amount: 1}, nil},
		{"no headers asked for", eth.GetBlockHeadersRequest{Origin: byNumber(1)}, nil},
	} {
		got := serveHeaders(ch, &tc.req)
		if len(got) != len(tc.want) {
			t.Fatalf("%s: %d headers, want %v", tc.name, len(got), tc.want)
		}
		for i, h := range got {
			if h.Hash() != hashes[tc.want[i]] {
				t.Fatalf("%s: header %d is block %d, want %d", tc.name, i, h.Number, tc.want[i])
			}
		}
	}
	if got := serveHeaders(ch, &eth.GetBlockHeadersRequest{Origin: byNumber(0), Amount: blocks}); len(got) != 1024 {
		t.Fatalf("%d headers in one answer, want 1024", len(got))
	}
}

// Only an old head loaded from disk counts as stale, until the first new head.
func TestStaleStart(t *testing.T) {
	now := time.Now()
	open := func(age time.Duration) (*chain.Chain, *types.Header) {
		ch, err := chain.Open("", params.PulseChainConfig, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ch.Close() })
		h := &types.Header{Number: big.NewInt(5), Difficulty: new(big.Int), Time: uint64(now.Add(-age).Unix())}
		ch.AddHeader(h)
		if _, err := ch.SetHead(h.Hash()); err != nil {
			t.Fatal(err)
		}
		return ch, h
	}
	var at verified.BlockRef
	ch, h := open(6 * time.Hour)
	stale := staleStart(ch, now)
	if !stale(at) {
		t.Fatal("old head from disk is not stale")
	}
	if staleStart(ch, now.Add(-staleStartMax))(at) {
		t.Fatal("still stale after the limit")
	}
	next := &types.Header{Number: big.NewInt(6), ParentHash: h.Hash(), Difficulty: new(big.Int), Time: uint64(now.Unix())}
	ch.AddHeader(next)
	ch.SetHead(next.Hash())
	if stale(at) {
		t.Fatal("still stale after a new head")
	}
	ch, _ = open(time.Minute)
	if staleStart(ch, now)(at) {
		t.Fatal("recent head is stale")
	}
	empty, err := chain.Open("", params.PulseChainConfig, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	defer empty.Close()
	if staleStart(empty, now)(at) {
		t.Fatal("first start is stale")
	}
}
