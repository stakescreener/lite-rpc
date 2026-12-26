package rpcapi

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/pulsechainlite/pulselite/internal/chain"
	"github.com/pulsechainlite/pulselite/internal/exec"
	"github.com/pulsechainlite/pulselite/internal/testutil"
	"github.com/pulsechainlite/pulselite/internal/verified"
)

// env is the setup() chain with access to the backend, so tests can
// change what the handlers see.
type env struct {
	tc *testutil.Chain
	ch *chain.Chain
	b  *Backend
	c  *rpc.Client
}

type envOpts struct {
	headerOnly map[int]bool // block numbers added without body and receipts
	noHead     bool         // no forkchoice update yet
	logsWindow uint64
	corrupt    bool // the state backend serves bad proofs
}

func newEnv(t *testing.T, o envOpts) *env {
	t.Helper()
	tc := testutil.NewChain(6)
	logs := o.logsWindow
	if logs == 0 {
		logs = 1024
	}
	ch, err := chain.Open("", tc.Config, chain.Windows{Headers: 8192, Logs: logs, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	ch.AddHeader(tc.Genesis.Header())
	for i, b := range tc.Blocks {
		if o.headerOnly[i+1] {
			ch.AddHeader(b.Header())
			continue
		}
		ch.AddBlock(b)
		ch.SetReceipts(b.Hash(), tc.Receipts[i])
	}
	if !o.noHead {
		if _, err := ch.SetHead(tc.Blocks[len(tc.Blocks)-1].Hash()); err != nil {
			t.Fatal(err)
		}
		ch.SetFinalized(tc.Blocks[1].Hash())
	}
	src := verified.NewSource(memorydb.New(), &testutil.Backend{C: tc, Corrupt: o.corrupt}, ch)
	b := &Backend{Chain: ch, Exec: exec.New(tc.Config, src, ch, 40), GasCap: 50_000_000, StateWindow: 120}
	srv := rpc.NewServer()
	srv.RegisterName("eth", NewEthAPI(b))
	srv.RegisterName("net", NewNetAPI(369, nil))
	srv.RegisterName("web3", Web3API{})
	t.Cleanup(srv.Stop)
	return &env{tc: tc, ch: ch, b: b, c: rpc.DialInProc(srv)}
}

func (e *env) call(t *testing.T, result any, method string, args ...any) error {
	t.Helper()
	return e.c.CallContext(context.Background(), result, method, args...)
}

func (e *env) mustCall(t *testing.T, result any, method string, args ...any) {
	t.Helper()
	if err := e.call(t, result, method, args...); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
}

func wantErr(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %s", err, want)
	}
}

// fakeHistory serves headers from outside the window.
type fakeHistory struct {
	headers map[common.Hash]*types.Header
	err     error
	asked   []uint64
}

func (f *fakeHistory) HeaderByHash(_ context.Context, h common.Hash) (*types.Header, error) {
	if f.err != nil {
		return nil, f.err
	}
	if hdr := f.headers[h]; hdr != nil {
		return hdr, nil
	}
	return nil, errors.New("unknown header")
}

func (f *fakeHistory) HeadersDescending(_ context.Context, from, count uint64) ([]*types.Header, error) {
	f.asked = append(f.asked, from, count)
	if f.err != nil {
		return nil, f.err
	}
	for _, h := range f.headers {
		if h.Number.Uint64() == from {
			return []*types.Header{h}, nil
		}
	}
	return nil, errors.New("unknown header")
}

func TestStatusMethods(t *testing.T) {
	e := newEnv(t, envOpts{})
	var accounts []common.Address
	e.mustCall(t, &accounts, "eth_accounts")
	if accounts == nil || len(accounts) != 0 {
		t.Fatalf("eth_accounts = %v, want []", accounts)
	}
	var mining bool
	e.mustCall(t, &mining, "eth_mining")
	var hashrate, uncles hexutil.Uint64
	e.mustCall(t, &hashrate, "eth_hashrate")
	if mining || hashrate != 0 {
		t.Fatalf("mining %v, hashrate %d", mining, hashrate)
	}
	e.mustCall(t, &uncles, "eth_getUncleCountByBlockNumber", "latest")
	if uncles != 0 {
		t.Fatalf("uncle count %d", uncles)
	}
	e.mustCall(t, &uncles, "eth_getUncleCountByBlockHash", e.tc.Blocks[0].Hash())
	if uncles != 0 {
		t.Fatalf("uncle count %d", uncles)
	}
	var listening bool
	e.mustCall(t, &listening, "net_listening")
	var peers hexutil.Uint
	e.mustCall(t, &peers, "net_peerCount")
	if !listening || peers != 0 {
		t.Fatalf("listening %v, peers %d", listening, peers)
	}
	var sha hexutil.Bytes
	e.mustCall(t, &sha, "web3_sha3", hexutil.Bytes("abc"))
	if common.BytesToHash(sha) != crypto.Keccak256Hash([]byte("abc")) {
		t.Fatalf("web3_sha3 = %x", sha)
	}
}

func TestSyncing(t *testing.T) {
	e := newEnv(t, envOpts{})
	var syncing any
	e.mustCall(t, &syncing, "eth_syncing")
	if syncing != false {
		t.Fatalf("eth_syncing without a network head = %v, want false", syncing)
	}
	network := uint64(6 + syncingLag)
	e.b.NetworkHead = func() uint64 { return network }
	e.mustCall(t, &syncing, "eth_syncing")
	if syncing != false {
		t.Fatalf("eth_syncing %d blocks behind = %v, want false", syncingLag, syncing)
	}
	network = 6 + syncingLag + 1
	var progress map[string]hexutil.Uint64
	e.mustCall(t, &progress, "eth_syncing")
	if len(progress) != 3 || progress["startingBlock"] != 6 || progress["currentBlock"] != 6 || progress["highestBlock"] != 10 {
		t.Fatalf("eth_syncing = %v", progress)
	}
}

func TestNoHeadYet(t *testing.T) {
	e := newEnv(t, envOpts{noHead: true})
	// Before a forkchoice update the highest header stands in for the head.
	var num hexutil.Uint64
	e.mustCall(t, &num, "eth_blockNumber")
	if num != 6 {
		t.Fatalf("eth_blockNumber = %d, want 6", num)
	}
	var gp hexutil.Big
	wantErr(t, e.call(t, &gp, "eth_gasPrice"), errNoHead.Error())
	var logs []any
	wantErr(t, e.call(t, &logs, "eth_getLogs", map[string]any{}), errNoHead.Error())
	var tip hexutil.Big
	e.mustCall(t, &tip, "eth_maxPriorityFeePerGas")
	if tip.ToInt().Cmp(big.NewInt(0)) != 0 {
		t.Fatalf("tip without head = %s, want 0", tip.ToInt())
	}

	empty, err := chain.Open("", e.tc.Config, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	api := NewEthAPI(&Backend{Chain: empty, Exec: e.b.Exec})
	if _, err := api.BlockNumber(); err != errNoHead {
		t.Fatalf("BlockNumber err = %v, want %v", err, errNoHead)
	}
	s, err := api.Syncing()
	if m, ok := s.(map[string]hexutil.Uint64); err != nil || !ok || len(m) != 3 || m["highestBlock"] != 0 {
		t.Fatalf("Syncing = %v, %v; want zero progress", s, err)
	}
	if _, err := api.SendRawTransaction(context.Background(), signedTx(t, e.tc, 0, big.NewInt(1))); err != errNoHead {
		t.Fatalf("SendRawTransaction err = %v, want %v", err, errNoHead)
	}
	if _, err := api.GetBlockByNumber(context.Background(), rpc.LatestBlockNumber, false); err != errNoHead {
		t.Fatalf("GetBlockByNumber err = %v, want %v", err, errNoHead)
	}
}

func TestMinimalEthAPI(t *testing.T) {
	e := newEnv(t, envOpts{})
	srv := rpc.NewServer()
	srv.RegisterName("eth", NewMinimalEthAPI(NewEthAPI(e.b)))
	defer srv.Stop()
	c := rpc.DialInProc(srv)
	var id hexutil.Big
	if err := c.Call(&id, "eth_chainId"); err != nil || id.ToInt().Int64() != 369 {
		t.Fatalf("eth_chainId = %s, %v", id.ToInt(), err)
	}
	var num hexutil.Uint64
	if err := c.Call(&num, "eth_blockNumber"); err != nil || num != 6 {
		t.Fatalf("eth_blockNumber = %d, %v", num, err)
	}
	var syncing any
	if err := c.Call(&syncing, "eth_syncing"); err != nil || syncing != false {
		t.Fatalf("eth_syncing = %v, %v", syncing, err)
	}
	var bal hexutil.Big
	err := c.Call(&bal, "eth_getBalance", e.tc.Sender, "latest")
	wantErr(t, err, "the method eth_getBalance does not exist/is not available")
}

func TestBlockSelectors(t *testing.T) {
	e := newEnv(t, envOpts{})
	var blk map[string]any
	for _, c := range []struct {
		tag  string
		want common.Hash
	}{
		{"latest", e.tc.Blocks[5].Hash()},
		{"pending", e.tc.Blocks[5].Hash()},
		{"finalized", e.tc.Blocks[1].Hash()},
		{"earliest", e.tc.Genesis.Hash()},
		{"0x3", e.tc.Blocks[2].Hash()},
	} {
		e.mustCall(t, &blk, "eth_getBlockByNumber", c.tag, false)
		if blk["hash"] != c.want.Hex() {
			t.Fatalf("%s: hash %v, want %s", c.tag, blk["hash"], c.want.Hex())
		}
	}
	err := e.call(t, &blk, "eth_getBlockByNumber", "safe", false)
	wantErr(t, err, "safe block not known yet")
	e.ch.SetSafe(e.tc.Blocks[3].Hash())
	e.mustCall(t, &blk, "eth_getBlockByNumber", "safe", false)
	if blk["hash"] != e.tc.Blocks[3].Hash().Hex() {
		t.Fatalf("safe: hash %v", blk["hash"])
	}

	blk = map[string]any{"stale": true}
	e.mustCall(t, &blk, "eth_getBlockByNumber", "0x64", false)
	if blk != nil {
		t.Fatalf("block outside the window = %v, want null", blk)
	}

	fresh := newEnv(t, envOpts{noHead: true})
	err = fresh.call(t, &blk, "eth_getBlockByNumber", "finalized", false)
	wantErr(t, err, "finalized block not known yet")
}

func TestStateByBlockHash(t *testing.T) {
	e := newEnv(t, envOpts{})
	b3 := e.tc.Blocks[2]
	var bal hexutil.Big
	e.mustCall(t, &bal, "eth_getBalance", e.tc.Sender, map[string]any{"blockHash": b3.Hash()})
	if bal.ToInt().Cmp(e.tc.Balance(b3.Root(), e.tc.Sender).ToBig()) != 0 {
		t.Fatalf("balance at block 3 = %s", bal.ToInt())
	}
	unknown := common.Hash{0xaa}
	err := e.call(t, &bal, "eth_getBalance", e.tc.Sender, map[string]any{"blockHash": unknown})
	wantErr(t, err, fmt.Sprintf("block %x: %v", unknown, ErrNotInWindow))

	// A side block is found by hash but is not canonical.
	side := e.tc.Fork(e.tc.Blocks[4], 1, 7)[0]
	e.ch.AddBlock(side)
	e.mustCall(t, &bal, "eth_getBalance", e.tc.Sender, map[string]any{"blockHash": side.Hash()})
	err = e.call(t, &bal, "eth_getBalance", e.tc.Sender, map[string]any{"blockHash": side.Hash(), "requireCanonical": true})
	wantErr(t, err, fmt.Sprintf("hash %x is not currently canonical", side.Hash()))

	err = e.call(t, &bal, "eth_getBalance", e.tc.Sender, "0x64")
	wantErr(t, err, fmt.Sprintf("block #100: %v", ErrNotInWindow))
	var nonce *hexutil.Uint64
	err = e.call(t, &nonce, "eth_getTransactionCount", e.tc.Sender, "0x64")
	wantErr(t, err, fmt.Sprintf("block #100: %v", ErrNotInWindow))
}

func TestStateOutsideServedWindow(t *testing.T) {
	e := newEnv(t, envOpts{})
	e.b.NetworkHead = func() uint64 { return 200 }
	var bal hexutil.Big
	err := e.call(t, &bal, "eth_getBalance", e.tc.Sender, "0x2")
	wantErr(t, err, "state for block #2 not available yet: the consensus client is 198 blocks behind the network head (state is served for the most recent ~120 blocks)")
	var ret hexutil.Bytes
	err = e.call(t, &ret, "eth_call", map[string]any{"to": e.tc.Store}, "0x2")
	wantErr(t, err, "state for block #2 not available yet: the consensus client is 198 blocks behind the network head (state is served for the most recent ~120 blocks)")
	var gas hexutil.Uint64
	err = e.call(t, &gas, "eth_estimateGas", map[string]any{"to": e.tc.Store}, "0x2")
	wantErr(t, err, "state for block #2 not available yet: the consensus client is 198 blocks behind the network head (state is served for the most recent ~120 blocks)")

	// Within the window the state is read as usual.
	e.b.NetworkHead = func() uint64 { return 2 + 120 }
	e.mustCall(t, &bal, "eth_getBalance", e.tc.Sender, "0x2")
	// Once the state root is cached it is served whatever the network head.
	e.b.NetworkHead = func() uint64 { return 200 }
	e.mustCall(t, &bal, "eth_getBalance", e.tc.Sender, "0x2")
}

func TestStateErrorForOldBlock(t *testing.T) {
	e := newEnv(t, envOpts{corrupt: true})
	var bal hexutil.Big
	inner := e.call(t, &bal, "eth_getBalance", e.tc.Sender, "0x2")
	if inner == nil {
		t.Fatal("corrupt proofs accepted")
	}
	e.b.StateWindow = 2
	err := e.call(t, &bal, "eth_getBalance", e.tc.Sender, "0x2")
	wantErr(t, err, fmt.Sprintf("state for block #2 not available: the lite node serves state for the most recent ~2 blocks (%v)", inner))
	// The head itself is inside the window: the error is not rewritten.
	headErr := e.call(t, &bal, "eth_getBalance", e.tc.Sender, "latest")
	if headErr == nil || headErr.Error() == err.Error() {
		t.Fatalf("head error = %v", headErr)
	}
}

func TestBlockByHashAndCounts(t *testing.T) {
	e := newEnv(t, envOpts{headerOnly: map[int]bool{4: true}})
	b3, b4 := e.tc.Blocks[2], e.tc.Blocks[3]
	var blk map[string]any
	e.mustCall(t, &blk, "eth_getBlockByHash", b3.Hash(), true)
	if blk["hash"] != b3.Hash().Hex() || len(blk["transactions"].([]any)) != len(b3.Transactions()) {
		t.Fatalf("block 3 = %v", blk["hash"])
	}
	e.mustCall(t, &blk, "eth_getBlockByHash", common.Hash{0xaa}, false)
	if blk != nil {
		t.Fatalf("unknown block = %v, want null", blk)
	}
	// A header without a body is served without transactions.
	e.mustCall(t, &blk, "eth_getBlockByHash", b4.Hash(), false)
	if blk["hash"] != b4.Hash().Hex() || blk["transactions"] != nil || blk["size"] != nil {
		t.Fatalf("header-only block = %v", blk)
	}

	var count *hexutil.Uint
	e.mustCall(t, &count, "eth_getBlockTransactionCountByHash", b3.Hash())
	if count == nil || int(*count) != len(b3.Transactions()) {
		t.Fatalf("count by hash = %v", count)
	}
	e.mustCall(t, &count, "eth_getBlockTransactionCountByNumber", "0x3")
	if count == nil || int(*count) != len(b3.Transactions()) {
		t.Fatalf("count by number = %v", count)
	}
	e.mustCall(t, &count, "eth_getBlockTransactionCountByHash", b4.Hash())
	if count != nil {
		t.Fatalf("count without body = %d, want null", *count)
	}
	e.mustCall(t, &count, "eth_getBlockTransactionCountByNumber", "0x64")
	if count != nil {
		t.Fatalf("count outside window = %d, want null", *count)
	}
	err := e.call(t, &count, "eth_getBlockTransactionCountByNumber", "safe")
	wantErr(t, err, "safe block not known yet")
}

func TestFetchBodyForFullTransactions(t *testing.T) {
	e := newEnv(t, envOpts{headerOnly: map[int]bool{4: true}})
	b4 := e.tc.Blocks[3]
	var fetched []common.Hash
	fetchErr := errors.New("no peer has the body")
	e.b.FetchBody = func(_ context.Context, h common.Hash) error {
		fetched = append(fetched, h)
		return fetchErr
	}
	var blk map[string]any
	wantErr(t, e.call(t, &blk, "eth_getBlockByNumber", "0x4", true), fetchErr.Error())
	wantErr(t, e.call(t, &blk, "eth_getBlockByHash", b4.Hash(), true), fetchErr.Error())
	if len(fetched) != 2 || fetched[0] != b4.Hash() || fetched[1] != b4.Hash() {
		t.Fatalf("fetched %v", fetched)
	}
	// Without full transactions the block is served without their hashes
	// when no peer has the body, and the engine endpoint does not ask.
	blk = nil
	e.mustCall(t, &blk, "eth_getBlockByNumber", "0x4", false)
	if blk["hash"] != b4.Hash().Hex() || len(fetched) != 3 {
		t.Fatalf("block %v, fetched %d times", blk["hash"], len(fetched))
	}
	e.b.Engine = true
	e.mustCall(t, &blk, "eth_getBlockByNumber", "0x4", false)
	e.b.Engine = false
	if len(fetched) != 3 {
		t.Fatal("engine endpoint fetched a body for a header")
	}
	e.b.FetchBody = func(_ context.Context, h common.Hash) error {
		e.ch.AddBlock(b4)
		return nil
	}
	e.mustCall(t, &blk, "eth_getBlockByNumber", "0x4", false)
	if txs, _ := blk["transactions"].([]any); len(txs) != len(b4.Transactions()) {
		t.Fatalf("transactions = %v, want %d hashes", blk["transactions"], len(b4.Transactions()))
	}
	e.mustCall(t, &blk, "eth_getBlockByNumber", "0x4", true)
	if len(blk["transactions"].([]any)) != len(b4.Transactions()) {
		t.Fatal("fetched body not served")
	}
	// Bodies already held are not fetched again.
	e.b.FetchBody = func(context.Context, common.Hash) error { t.Fatal("body fetched again"); return nil }
	e.mustCall(t, &blk, "eth_getBlockByHash", b4.Hash(), true)
}

func TestEngineHistoryLookups(t *testing.T) {
	e := newEnv(t, envOpts{})
	old := &types.Header{Number: big.NewInt(100), Difficulty: big.NewInt(0), Extra: []byte("old")}
	hist := &fakeHistory{headers: map[common.Hash]*types.Header{old.Hash(): old}}
	e.b.History = hist

	// The public endpoint never asks the network.
	var blk map[string]any
	e.mustCall(t, &blk, "eth_getBlockByNumber", "0x64", false)
	if blk != nil || len(hist.asked) != 0 {
		t.Fatalf("public endpoint: block %v, history asked %v", blk, hist.asked)
	}
	e.mustCall(t, &blk, "eth_getBlockByHash", old.Hash(), false)
	if blk != nil {
		t.Fatalf("public endpoint: block by hash %v", blk)
	}

	e.b.Engine = true
	e.mustCall(t, &blk, "eth_getBlockByNumber", "0x64", false)
	if blk["hash"] != old.Hash().Hex() || len(hist.asked) != 2 || hist.asked[0] != 100 || hist.asked[1] != 1 {
		t.Fatalf("engine: block %v, history asked %v", blk["hash"], hist.asked)
	}
	e.mustCall(t, &blk, "eth_getBlockByHash", old.Hash(), false)
	if blk["hash"] != old.Hash().Hex() {
		t.Fatalf("engine: block by hash %v", blk["hash"])
	}
	if e.ch.Header(old.Hash()) == nil {
		t.Fatal("header fetched by hash was not added to the chain")
	}
	e.mustCall(t, &blk, "eth_getBlockByHash", common.Hash{0xbb}, false)
	if blk != nil {
		t.Fatalf("engine: unknown hash = %v, want null", blk)
	}

	hist.err = errors.New("history unavailable")
	wantErr(t, e.call(t, &blk, "eth_getBlockByNumber", "0x65", false), "history unavailable")
}

func TestTransactionsByIndex(t *testing.T) {
	e := newEnv(t, envOpts{})
	b3 := e.tc.Blocks[2]
	want := b3.Transactions()[1]
	var tx *RPCTransaction
	e.mustCall(t, &tx, "eth_getTransactionByBlockHashAndIndex", b3.Hash(), "0x1")
	if tx == nil || tx.Hash != want.Hash() || uint64(*tx.TransactionIndex) != 1 || *tx.BlockHash != b3.Hash() {
		t.Fatalf("by hash and index = %+v", tx)
	}
	e.mustCall(t, &tx, "eth_getTransactionByBlockNumberAndIndex", "0x3", "0x1")
	if tx == nil || tx.Hash != want.Hash() || tx.From != e.tc.Sender {
		t.Fatalf("by number and index = %+v", tx)
	}
	e.mustCall(t, &tx, "eth_getTransactionByBlockHashAndIndex", b3.Hash(), hexutil.EncodeUint64(uint64(len(b3.Transactions()))))
	if tx != nil {
		t.Fatalf("index past the end = %+v, want null", tx)
	}
	e.mustCall(t, &tx, "eth_getTransactionByBlockNumberAndIndex", "0x64", "0x0")
	if tx != nil {
		t.Fatalf("block outside window = %+v, want null", tx)
	}
	wantErr(t, e.call(t, &tx, "eth_getTransactionByBlockNumberAndIndex", "safe", "0x0"), "safe block not known yet")
	e.mustCall(t, &tx, "eth_getTransactionByHash", common.Hash{0xaa})
	if tx != nil {
		t.Fatalf("unknown transaction = %+v, want null", tx)
	}
}

func TestReceiptsFetchedWhenMissing(t *testing.T) {
	e := newEnv(t, envOpts{})
	b3 := e.tc.Blocks[2]
	// Drop the stored receipts by rebuilding the chain with bodies only.
	ch, err := chain.Open("", e.tc.Config, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	ch.AddHeader(e.tc.Genesis.Header())
	for _, b := range e.tc.Blocks {
		ch.AddBlock(b)
	}
	if _, err := ch.SetHead(e.tc.Blocks[5].Hash()); err != nil {
		t.Fatal(err)
	}
	e.b.Chain = ch
	tx := b3.Transactions()[0]

	var rcpt map[string]any
	wantErr(t, e.call(t, &rcpt, "eth_getTransactionReceipt", tx.Hash()), "receipts not available")
	var all []map[string]any
	wantErr(t, e.call(t, &all, "eth_getBlockReceipts", "0x3"), "receipts not available")

	var asked []common.Hash
	e.b.FetchReceipts = func(_ context.Context, h common.Hash) (types.Receipts, error) {
		asked = append(asked, h)
		return e.tc.Receipts[2], nil
	}
	e.mustCall(t, &rcpt, "eth_getTransactionReceipt", tx.Hash())
	if rcpt["transactionHash"] != tx.Hash().Hex() || rcpt["blockHash"] != b3.Hash().Hex() {
		t.Fatalf("receipt = %v", rcpt)
	}
	e.mustCall(t, &all, "eth_getBlockReceipts", "0x3")
	if len(all) != len(b3.Transactions()) || len(asked) != 2 || asked[0] != b3.Hash() {
		t.Fatalf("%d receipts, fetched for %v", len(all), asked)
	}
	for i, r := range all {
		if r["transactionHash"] != b3.Transactions()[i].Hash().Hex() {
			t.Fatalf("receipt %d = %v", i, r["transactionHash"])
		}
	}
	e.mustCall(t, &rcpt, "eth_getTransactionReceipt", common.Hash{0xaa})
	if rcpt != nil {
		t.Fatalf("unknown transaction receipt = %v, want null", rcpt)
	}
}

func TestBlockReceiptsNeedBody(t *testing.T) {
	e := newEnv(t, envOpts{headerOnly: map[int]bool{4: true}})
	var all []map[string]any
	wantErr(t, e.call(t, &all, "eth_getBlockReceipts", "0x4"), fmt.Sprintf("block body #4: %v", ErrNotInWindow))
	wantErr(t, e.call(t, &all, "eth_getBlockReceipts", "0x64"), fmt.Sprintf("block #100: %v", ErrNotInWindow))
	e.mustCall(t, &all, "eth_getBlockReceipts", map[string]any{"blockHash": e.tc.Blocks[1].Hash()})
	if len(all) != len(e.tc.Receipts[1]) {
		t.Fatalf("%d receipts, want %d", len(all), len(e.tc.Receipts[1]))
	}
}

func TestIsNotInWindow(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{ErrNotInWindow, true},
		{fmt.Errorf("block #5: %w", ErrNotInWindow), true},
		{errors.New("state for block #2 not available: old"), true},
		{errors.New("boom"), false},
	} {
		if got := IsNotInWindow(c.err); got != c.want {
			t.Errorf("IsNotInWindow(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}
