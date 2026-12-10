package follow

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/pulsechainlite/pulselite/internal/testutil"
	"github.com/pulsechainlite/pulselite/internal/upstream"
)

// Replies saved from rpc.pulsechain.com (369) and rpc.v4.testnet.pulsechain.com
// (943), both Erigon 2.4.1, and from checkpoint.pulsechain.com (Checkpointz).
var savedBlocks = []struct {
	chain            string
	number           uint64
	hash             common.Hash
	txs, withdrawals int
	receipts         int
}{
	{"369", 28236936, common.HexToHash("0x714f05bf2010f978ee67b1003b1774b7507e350b073755702e72d4cf201545ce"), 26, 16, 26},
	{"943", 26080692, common.HexToHash("0x94bde6aed9a00898198f003c63d2013ae72d0ad35fa3b582014ac3f6371f3237"), 1, 5, 1},
}

// savedHistory serves the saved block, header and receipts of chain (and,
// with receiptsOf, another chain's receipts).
func savedHistory(t *testing.T, chain, receiptsOf string) *RPCHistory {
	t.Helper()
	srv := testutil.ReplayServer(t, "testdata", func(method string, params []json.RawMessage) string {
		switch {
		case method == "eth_getBlockByHash" && len(params) == 2 && string(params[1]) == "true":
			return "block_" + chain + ".json"
		case method == "eth_getBlockByHash", method == "eth_getBlockByNumber":
			return "header_" + chain + ".json"
		case method == "eth_getBlockReceipts":
			return "receipts_" + receiptsOf + ".json"
		}
		return ""
	})
	pool, err := upstream.NewPool([]string{srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return &RPCHistory{Pool: pool}
}

func TestSavedBlockReplies(t *testing.T) {
	ctx := context.Background()
	for _, b := range savedBlocks {
		hist := savedHistory(t, b.chain, b.chain)
		h, err := hist.HeaderByHash(ctx, b.hash)
		if err != nil {
			t.Fatalf("%s header: %v", b.chain, err)
		}
		if h.Number.Uint64() != b.number || h.WithdrawalsHash == nil || h.BaseFee == nil {
			t.Fatalf("%s header #%d (withdrawals root %v, base fee %v), want #%d with both", b.chain, h.Number, h.WithdrawalsHash, h.BaseFee, b.number)
		}
		body, err := hist.Body(ctx, h)
		if err != nil {
			t.Fatalf("%s body: %v", b.chain, err)
		}
		if len(body.Transactions) != b.txs || len(body.Withdrawals) != b.withdrawals {
			t.Fatalf("%s body: %d txs, %d withdrawals; want %d, %d", b.chain, len(body.Transactions), len(body.Withdrawals), b.txs, b.withdrawals)
		}
		rs, err := hist.BlockReceipts(ctx, h)
		if err != nil {
			t.Fatalf("%s receipts: %v", b.chain, err)
		}
		if len(rs) != b.receipts || rs[0].BlockHash != b.hash || rs[0].TxHash != body.Transactions[0].Hash() {
			t.Fatalf("%s receipts: %d, first for %x in %x", b.chain, len(rs), rs[0].TxHash, rs[0].BlockHash)
		}
		hs, err := hist.HeadersDescending(ctx, b.number, 1)
		if err != nil || len(hs) != 1 || hs[0].Hash() != b.hash {
			t.Fatalf("%s headers by number: %v, %v", b.chain, hs, err)
		}
	}
	// Real receipts of the wrong block must not pass the receipts root check.
	hist := savedHistory(t, "369", "943")
	h, err := hist.HeaderByHash(ctx, savedBlocks[0].hash)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hist.BlockReceipts(ctx, h); err == nil || !strings.Contains(err.Error(), "receipts root mismatch") {
		t.Fatalf("receipts of another block: %v, want a root mismatch", err)
	}
	// A header asked for by another hash is rejected.
	if _, err := hist.HeaderByHash(ctx, savedBlocks[1].hash); err == nil {
		t.Fatal("header accepted for another hash")
	}
}

// beaconReplay serves saved Beacon API replies. Checkpointz has no blinded
// blocks endpoint, so the saved full block (same payload fields, under
// execution_payload) answers it. edit can change a reply before it is sent.
func beaconReplay(t *testing.T, edit func(path string, body []byte) []byte) *BeaconClient {
	t.Helper()
	files := map[string]string{
		"/eth/v1/beacon/blinded_blocks/finalized": "beacon_block_369.json",
		"/eth/v1/node/syncing":                    "beacon_syncing_369.json",
		"/eth/v1/node/peer_count":                 "beacon_peer_count_369.json",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, ok := files[r.URL.Path]
		if !ok {
			name = "beacon_blinded_404.txt" // what checkpoint.pulsechain.com answers
			w.WriteHeader(http.StatusNotFound)
		}
		data, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Error(err)
		}
		if edit != nil {
			data = edit(r.URL.Path, data)
		}
		w.Write(data)
	}))
	t.Cleanup(srv.Close)
	return NewBeaconClient(srv.URL)
}

func TestSavedBeaconReplies(t *testing.T) {
	ctx := context.Background()
	finalized, err := os.ReadFile("testdata/header_369_finalized.json")
	if err != nil {
		t.Fatal(err)
	}
	var hdr struct {
		Result struct {
			Hash      common.Hash `json:"hash"`
			StateRoot common.Hash `json:"stateRoot"`
		} `json:"result"`
	}
	if err := json.Unmarshal(finalized, &hdr); err != nil {
		t.Fatal(err)
	}
	check := func(what string, c *BeaconClient) {
		ref, err := c.ExecutionPayload(ctx, "finalized")
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		// The beacon block's payload is the block rpc.pulsechain.com serves.
		want := PayloadRef{BlockHash: hdr.Result.Hash, BlockNumber: 28236852, StateRoot: hdr.Result.StateRoot, Slot: 11275584}
		if *ref != want {
			t.Fatalf("%s: payload %+v, want %+v", what, *ref, want)
		}
	}
	check("saved block", beaconReplay(t, nil))
	// Some beacon APIs send execution_optimistic and finalized as strings
	// ("false"); they are not read, so they must not break decoding.
	check("string flags", beaconReplay(t, func(path string, b []byte) []byte {
		return []byte(strings.Replace(string(b), `{"data":`, `{"execution_optimistic":"false","finalized":"true","data":`, 1))
	}))

	c := beaconReplay(t, nil)
	st, err := c.Syncing(ctx)
	if err != nil || *st != (SyncStatus{HeadSlot: 11275680}) {
		t.Fatalf("syncing = %+v, %v; want head slot 11275680, synced", st, err)
	}
	if n, err := c.PeerCount(ctx); err != nil || n != 8 {
		t.Fatalf("peer count = %d, %v; want 8", n, err)
	}
	if _, err := c.ExecutionPayload(ctx, "head"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("missing endpoint: %v, want HTTP 404", err)
	}
}
