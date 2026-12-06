package follow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/pulsechainlite/pulselite/internal/testutil"
	"github.com/pulsechainlite/pulselite/internal/upstream"
)

// fakeEth answers block and receipt queries from a generated chain. Entries
// in override replace the answer for a block hash or number.
type fakeEth struct {
	tc       *testutil.Chain
	override map[string]json.RawMessage
}

func (f *fakeEth) block(b *types.Block, full bool) (json.RawMessage, error) {
	enc, err := json.Marshal(b.Header())
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(enc, &m); err != nil {
		return nil, err
	}
	if full {
		m["transactions"] = b.Transactions()
	}
	if b.Withdrawals() != nil {
		m["withdrawals"] = b.Withdrawals()
	}
	return json.Marshal(m)
}

func (f *fakeEth) find(h common.Hash) *types.Block {
	for _, b := range append([]*types.Block{f.tc.Genesis}, f.tc.Blocks...) {
		if b.Hash() == h {
			return b
		}
	}
	return nil
}

func (f *fakeEth) GetBlockByHash(h common.Hash, full bool) (json.RawMessage, error) {
	if raw, ok := f.override[h.Hex()]; ok {
		return raw, nil
	}
	if b := f.find(h); b != nil {
		return f.block(b, full)
	}
	return json.RawMessage("null"), nil
}

func (f *fakeEth) GetBlockByNumber(n hexutil.Uint64, _ bool) (json.RawMessage, error) {
	if raw, ok := f.override[fmt.Sprint(uint64(n))]; ok {
		return raw, nil
	}
	if n == 0 {
		return f.block(f.tc.Genesis, false)
	}
	if int(n) > len(f.tc.Blocks) {
		return nil, errors.New("block not found")
	}
	return f.block(f.tc.Blocks[n-1], false)
}

func (f *fakeEth) GetBlockReceipts(h common.Hash) (json.RawMessage, error) {
	if raw, ok := f.override["receipts:"+h.Hex()]; ok {
		return raw, nil
	}
	for i, b := range f.tc.Blocks {
		if b.Hash() == h {
			return receiptsJSON(f.tc.Receipts[i])
		}
	}
	return json.RawMessage("[]"), nil
}

// receiptsJSON encodes receipts as an upstream does: logs are never null.
func receiptsJSON(rs types.Receipts) (json.RawMessage, error) {
	out := make([]types.Receipt, len(rs))
	for i, r := range rs {
		out[i] = *r
		if out[i].Logs == nil {
			out[i].Logs = []*types.Log{}
		}
	}
	return json.Marshal(out)
}

func rpcHistory(t *testing.T, tc *testutil.Chain) (*RPCHistory, *fakeEth) {
	t.Helper()
	fake := &fakeEth{tc: tc, override: map[string]json.RawMessage{}}
	srv := rpc.NewServer()
	if err := srv.RegisterName("eth", fake); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Stop)
	return &RPCHistory{Pool: upstream.NewPoolFromClients(map[string]*rpc.Client{"fake": rpc.DialInProc(srv)})}, fake
}

func TestRPCHistoryHeaders(t *testing.T) {
	tc := testutil.NewChain(4)
	r, fake := rpcHistory(t, tc)
	ctx := context.Background()
	b := tc.Blocks[2]
	h, err := r.HeaderByHash(ctx, b.Hash())
	if err != nil || h.Hash() != b.Hash() {
		t.Fatalf("header = %v, %v", h, err)
	}
	hs, err := r.HeadersDescending(ctx, 4, 3)
	if err != nil || len(hs) != 3 || hs[0].Hash() != tc.Blocks[3].Hash() || hs[2].Hash() != tc.Blocks[1].Hash() {
		t.Fatalf("headers = %v, %v", hs, err)
	}

	// The upstream answers with another block for the hash.
	fake.override[b.Hash().Hex()], _ = fake.block(tc.Blocks[0], false)
	if _, err := r.HeaderByHash(ctx, b.Hash()); err == nil || err.Error() != "header hash mismatch" {
		t.Fatalf("err = %v, want header hash mismatch", err)
	}
	fake.override[b.Hash().Hex()] = json.RawMessage(`"garbage"`)
	if _, err := r.HeaderByHash(ctx, b.Hash()); err == nil || err.Error() != "json: cannot unmarshal string into Go value of type types.Header" {
		t.Fatalf("err = %v", err)
	}
	fake.override["3"], _ = fake.block(tc.Fork(tc.Blocks[1], 1, 4)[0], false)
	if _, err := r.HeadersDescending(ctx, 4, 3); err == nil || err.Error() != "headers do not link" {
		t.Fatalf("err = %v, want headers do not link", err)
	}
	fake.override["3"] = json.RawMessage(`"garbage"`)
	if _, err := r.HeadersDescending(ctx, 4, 3); err == nil ||
		err.Error() != "decode header #3: json: cannot unmarshal string into Go value of type types.Header" {
		t.Fatalf("err = %v", err)
	}
	if _, err := r.HeadersDescending(ctx, 9, 1); err == nil || err.Error() != "1/1 upstream requests failed, first: upstream fake: block not found" {
		t.Fatalf("err = %v", err)
	}
	if _, err := r.HeaderByHash(ctx, common.Hash{1}); err == nil || err.Error() != "missing required field 'parentHash' for Header" {
		t.Fatalf("unknown block: err = %v", err)
	}
}

func TestRPCHistoryBodies(t *testing.T) {
	tc := testutil.NewChain(3)
	r, fake := rpcHistory(t, tc)
	ctx := context.Background()
	withW, plain := tc.Blocks[0], tc.Blocks[1] // even blocks carry withdrawals
	body, err := r.Body(ctx, withW.Header())
	if err != nil || len(body.Transactions) != len(withW.Transactions()) || len(body.Withdrawals) != len(withW.Withdrawals()) {
		t.Fatalf("body = %+v, %v", body, err)
	}
	body, err = r.Body(ctx, plain.Header())
	if err != nil || body.Withdrawals == nil || len(body.Withdrawals) != 0 {
		t.Fatalf("block without withdrawals = %+v, %v", body, err)
	}
	bodies, err := r.BodiesBatch(ctx, []*types.Header{withW.Header(), plain.Header()})
	if err != nil || len(bodies) != 2 || len(bodies[1].Transactions) != len(plain.Transactions()) {
		t.Fatalf("bodies = %v, %v", bodies, err)
	}
	// Bodies without a withdrawals root carry no withdrawals.
	pre := types.CopyHeader(plain.Header())
	pre.WithdrawalsHash = nil
	fake.override[pre.Hash().Hex()], _ = fake.block(plain, true)
	if body, err := r.Body(ctx, pre); err != nil || body.Withdrawals != nil {
		t.Fatalf("pre-Shanghai body = %+v, %v", body, err)
	}

	fake.override[withW.Hash().Hex()], _ = fake.block(plain, true)
	if _, err := r.Body(ctx, withW.Header()); err == nil || err.Error() != "transactions root mismatch" {
		t.Fatalf("err = %v, want transactions root mismatch", err)
	}
	if _, err := r.BodiesBatch(ctx, []*types.Header{withW.Header()}); err == nil || err.Error() != "transactions root mismatch" {
		t.Fatalf("batch err = %v", err)
	}
	stripped, _ := fake.block(withW, true)
	var m map[string]any
	json.Unmarshal(stripped, &m)
	delete(m, "withdrawals")
	fake.override[withW.Hash().Hex()], _ = json.Marshal(m)
	if _, err := r.Body(ctx, withW.Header()); err == nil || err.Error() != "withdrawals root mismatch" {
		t.Fatalf("err = %v, want withdrawals root mismatch", err)
	}
	fake.override[withW.Hash().Hex()] = json.RawMessage(`{"transactions":5}`)
	if _, err := r.Body(ctx, withW.Header()); err == nil || err.Error() != "upstream fake: json: cannot unmarshal number into Go struct field .transactions of type []*types.Transaction" {
		t.Fatalf("err = %v", err)
	}
}

func TestRPCHistoryReceipts(t *testing.T) {
	tc := testutil.NewChain(3)
	r, fake := rpcHistory(t, tc)
	ctx := context.Background()
	h := tc.Blocks[1].Header()
	rs, err := r.BlockReceipts(ctx, h)
	if err != nil || len(rs) != len(tc.Receipts[1]) || rs[0].CumulativeGasUsed != tc.Receipts[1][0].CumulativeGasUsed {
		t.Fatalf("receipts = %v, %v", rs, err)
	}
	all, err := r.ReceiptsBatch(ctx, []*types.Header{tc.Blocks[0].Header(), h})
	if err != nil || len(all) != 2 || len(all[0]) != len(tc.Receipts[0]) {
		t.Fatalf("batch = %v, %v", all, err)
	}
	fake.override["receipts:"+h.Hash().Hex()], _ = receiptsJSON(tc.Receipts[2])
	if _, err := r.BlockReceipts(ctx, h); err == nil || err.Error() != "receipts root mismatch for #2" {
		t.Fatalf("err = %v, want receipts root mismatch for #2", err)
	}
	if _, err := r.ReceiptsBatch(ctx, []*types.Header{tc.Blocks[0].Header(), h}); err == nil || err.Error() != "receipts root mismatch for #2" {
		t.Fatalf("batch err = %v", err)
	}
}

func TestBeaconClientErrors(t *testing.T) {
	var status int
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status != 0 {
			w.WriteHeader(status)
		}
		fmt.Fprint(w, body)
	}))
	defer srv.Close()
	c := NewBeaconClient(srv.URL)
	ctx := context.Background()
	cases := []struct {
		status int
		body   string
		want   string
	}{
		{http.StatusNotFound, "", "beacon head: HTTP 404"},
		{0, `{"data":{"message":{"slot":"5","body":{}}}}`, "beacon head: no execution payload"},
		{0, `{"data":{"message":{"body":{"execution_payload":{"block_number":"x"}}}}}`, `beacon head: bad block number "x"`},
		{0, `nope`, "invalid character 'o' in literal null (expecting 'u')"},
	}
	for _, cs := range cases {
		status, body = cs.status, cs.body
		if _, err := c.ExecutionPayload(ctx, "head"); err == nil || err.Error() != cs.want {
			t.Errorf("%d %q: err = %v, want %s", cs.status, cs.body, err, cs.want)
		}
	}

	// Pre-Capella style blocks carry the full payload instead of a header.
	status, body = 0, `{"data":{"message":{"slot":"7","body":{"execution_payload":{"block_hash":"0x`+strings.Repeat("ab", 32)+`","block_number":"42"}}}}}`
	ref, err := c.ExecutionPayload(ctx, "finalized")
	if err != nil || ref.BlockNumber != 42 || ref.Slot != 7 || ref.BlockHash != common.HexToHash("0x"+strings.Repeat("ab", 32)) {
		t.Fatalf("ref = %+v, %v", ref, err)
	}

	body = `{"data":{"connected":"31"}}`
	if n, err := c.PeerCount(ctx); err != nil || n != 31 {
		t.Fatalf("peers = %d, %v", n, err)
	}
	body = `{"data":{"connected":"many"}}`
	if _, err := c.PeerCount(ctx); err == nil || err.Error() != `strconv.ParseUint: parsing "many": invalid syntax` {
		t.Fatalf("err = %v", err)
	}
	body = `nope`
	if _, err := c.PeerCount(ctx); err == nil {
		t.Fatal("bad peer count JSON accepted")
	}
	if _, err := c.Syncing(ctx); err == nil || err.Error() != "invalid character 'o' in literal null (expecting 'u')" {
		t.Fatalf("err = %v", err)
	}
	body = `{"data":{"head_slot":"9","sync_distance":"2","is_syncing":true,"is_optimistic":true}}`
	if st, err := c.Syncing(ctx); err != nil || *st != (SyncStatus{HeadSlot: 9, SyncDistance: 2, IsSyncing: true, IsOptimistic: true}) {
		t.Fatalf("status = %+v, %v", st, err)
	}

	bad := NewBeaconClient("http://bad\x7f")
	_, err = bad.ExecutionPayload(ctx, "head")
	wantURLErr(t, err, "/eth/v1/beacon/blinded_blocks/head")
	_, err = bad.Syncing(ctx)
	wantURLErr(t, err, "/eth/v1/node/syncing")
	_, err = bad.PeerCount(ctx)
	wantURLErr(t, err, "/eth/v1/node/peer_count")
	srv.Close()
	for _, call := range []func() error{
		func() error { _, err := c.ExecutionPayload(ctx, "head"); return err },
		func() error { _, err := c.Syncing(ctx); return err },
		func() error { _, err := c.PeerCount(ctx); return err },
	} {
		if err := call(); err == nil {
			t.Fatal("request to a closed server succeeded")
		}
	}
}

func wantURLErr(t *testing.T, err error, path string) {
	t.Helper()
	if want := fmt.Sprintf("parse %q: net/url: invalid control character in URL", "http://bad\x7f"+path); err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %s", err, want)
	}
}
