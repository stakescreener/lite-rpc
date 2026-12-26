package exec

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/pulsechainlite/pulselite/internal/chain"
	"github.com/pulsechainlite/pulselite/internal/testutil"
	"github.com/pulsechainlite/pulselite/internal/verified"
)

// newExecutorKV is newExecutor over a caller-provided cache.
func newExecutorKV(t *testing.T, cfg *params.ChainConfig, be verified.Backend, kv ethdb.KeyValueStore) (*Executor, *chain.Chain) {
	t.Helper()
	ch, err := chain.Open("", cfg, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	return New(cfg, verified.NewSource(kv, be, ch), ch, 40), ch
}

// undecodableRoot stores a blob that is not a trie node under its own hash
// and returns that hash, so opening a trie at it fails with a decode error.
func undecodableRoot(kv ethdb.KeyValueStore) common.Hash {
	blob := []byte("not a trie node")
	h := crypto.Keccak256Hash(blob)
	rawdb.WriteLegacyTrieNode(kv, h, blob)
	return h
}

func triedbOf(kv ethdb.KeyValueStore) *triedb.Database {
	return triedb.NewDatabase(rawdb.NewDatabase(kv), triedb.HashDefaults)
}

// headerWithRoot copies h with a different state root.
func headerWithRoot(h *types.Header, root common.Hash) *types.Header {
	c := types.CopyHeader(h)
	c.Root = root
	return c
}

// childHeader is a header on top of parent under cfg.
func childHeader(cfg *params.ChainConfig, parent *types.Header) *types.Header {
	return &types.Header{
		ParentHash: parent.Hash(),
		UncleHash:  types.EmptyUncleHash,
		Coinbase:   common.HexToAddress("0x00000000000000000000000000000000000c0b00"),
		Difficulty: new(big.Int),
		Number:     new(big.Int).Add(parent.Number, common.Big1),
		GasLimit:   parent.GasLimit,
		Time:       parent.Time + 10,
		BaseFee:    eip1559.CalcBaseFee(cfg, parent),
	}
}

func signTx(t *testing.T, tc *testutil.Chain, cfg *params.ChainConfig, txdata types.TxData) *types.Transaction {
	t.Helper()
	tx, err := types.SignNewTx(tc.Key, types.LatestSigner(cfg), txdata)
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func headState(tc *testutil.Chain) (*types.Header, *state.StateDB) {
	head := tc.Blocks[len(tc.Blocks)-1].Header()
	return head, tc.State(head.Root)
}

// TestChainContextLookups serves headers from the block window and returns
// nil for unknown hashes when no reader is bound.
func TestChainContextLookups(t *testing.T) {
	tc := testutil.NewChain(2)
	ex, ch := newExecutor(t, tc.Config, &testutil.Backend{C: tc})
	if ex.Config() != tc.Config {
		t.Fatal("executor returned a different chain config")
	}
	for _, b := range tc.Blocks {
		ch.AddHeader(b.Header())
	}
	head := tc.Blocks[1].Header()
	if _, err := ch.SetHead(head.Hash()); err != nil {
		t.Fatal(err)
	}
	cc := ex.NewChainContext(nil)
	if cc.Config() != tc.Config || cc.Engine() == nil {
		t.Fatal("chain context lost the config or engine")
	}
	if got := cc.CurrentHeader(); got == nil || got.Hash() != head.Hash() {
		t.Fatalf("current header %v, want %x", got, head.Hash())
	}
	first := tc.Blocks[0].Header()
	if got := cc.GetHeaderByNumber(1); got == nil || got.Hash() != first.Hash() {
		t.Fatalf("header #1 %v, want %x", got, first.Hash())
	}
	if got := cc.GetHeaderByHash(first.Hash()); got == nil || got.Number.Uint64() != 1 {
		t.Fatalf("header by hash %v, want #1", got)
	}
	if got := cc.GetHeader(first.Hash(), 1); got == nil || got.Hash() != first.Hash() {
		t.Fatalf("header %v, want %x", got, first.Hash())
	}
	if got := cc.GetHeader(tc.Genesis.Hash(), 0); got != nil {
		t.Fatalf("unknown header without a reader returned %x", got.Hash())
	}
}

// TestChainContextResolvesThroughReader fetches an ancestor header that is
// not in the block window through the bound reader.
func TestChainContextResolvesThroughReader(t *testing.T) {
	tc := testutil.NewChain(2)
	ex, ch := newExecutor(t, tc.Config, &testutil.Backend{C: tc})
	head := tc.Blocks[1].Header()
	ch.AddHeader(head)
	var got *types.Header
	stats, err := ex.Source().Run(context.Background(), head.Root, refOf(head), ex.MaxRounds, func(r *verified.Reader) error {
		got = ex.NewChainContext(r).GetHeader(tc.Genesis.Hash(), 0)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Hash() != tc.Genesis.Hash() {
		t.Fatalf("resolved header %v, want genesis %x", got, tc.Genesis.Hash())
	}
	if stats.Rounds != 2 {
		t.Fatalf("resolved in %d rounds, want 2", stats.Rounds)
	}
}

// TestValidateReportsEachMismatch names the first field that differs from
// the header.
func TestValidateReportsEachMismatch(t *testing.T) {
	tc := testutil.NewChain(1)
	b := tc.Blocks[0]
	h := b.Header()
	good := func() *Result {
		return &Result{Root: h.Root, ReceiptRoot: h.ReceiptHash, GasUsed: h.GasUsed, Bloom: h.Bloom}
	}
	if err := Validate(b, good()); err != nil {
		t.Fatal(err)
	}
	r := good()
	r.GasUsed++
	if err, want := Validate(b, r), "gas used mismatch: remote "+itoa(h.GasUsed)+" local "+itoa(h.GasUsed+1); err == nil || err.Error() != want {
		t.Fatalf("err %v, want %s", err, want)
	}
	r = good()
	r.Bloom[0] ^= 1
	if err := Validate(b, r); err == nil || err.Error() != "logs bloom mismatch" {
		t.Fatalf("err %v, want logs bloom mismatch", err)
	}
	r = good()
	r.ReceiptRoot = common.HexToHash("0x01")
	if err, want := Validate(b, r), "receipt root mismatch: remote "+h.ReceiptHash.Hex()[2:]+" local "+r.ReceiptRoot.Hex()[2:]; err == nil || err.Error() != want {
		t.Fatalf("err %v, want %s", err, want)
	}
	r = good()
	r.Root = common.HexToHash("0x02")
	if err, want := Validate(b, r), "state root mismatch: remote "+h.Root.Hex()[2:]+" local "+r.Root.Hex()[2:]; err == nil || err.Error() != want {
		t.Fatalf("err %v, want %s", err, want)
	}
}

func itoa(v uint64) string { return new(big.Int).SetUint64(v).String() }

// TestInvalidSignatureRejected rejects a block whose transaction is signed
// for another chain.
func TestInvalidSignatureRejected(t *testing.T) {
	tc := testutil.NewChain(1)
	ex, ch := newExecutor(t, tc.Config, &testutil.Backend{C: tc})
	parent := tc.Blocks[0].Header()
	ch.AddHeader(parent)
	other := *tc.Config
	other.ChainID = big.NewInt(1)
	to := common.HexToAddress("0x1234")
	tx := signTx(t, tc, &other, &types.DynamicFeeTx{ChainID: other.ChainID, Nonce: 0, GasTipCap: common.Big1,
		GasFeeCap: big.NewInt(params.GWei * 100), Gas: 21000, To: &to})
	block := types.NewBlock(childHeader(tc.Config, parent), &types.Body{Transactions: types.Transactions{tx}}, nil, trie.NewStackTrie(nil))
	_, err := ex.ExecuteBlock(context.Background(), block, parent)
	var ib *InvalidBlockError
	if !errors.As(err, &ib) {
		t.Fatalf("err %v, want an invalid block error", err)
	}
	if !errors.Is(err, types.ErrInvalidChainId) {
		t.Fatalf("err %v, want %v", err, types.ErrInvalidChainId)
	}
	if want := "invalid block: tx 0: " + errors.Unwrap(ib.Err).Error(); err.Error() != want {
		t.Fatalf("err %q, want %q", err, want)
	}
}

// TestFailingTransactionRejected rejects a block whose transaction fails
// even with relaxed discovery checks, once all state is verified. Without
// prefetch the first round misses the sender and skips the transaction.
func TestFailingTransactionRejected(t *testing.T) {
	tc := testutil.NewChain(1)
	parent := tc.Blocks[0].Header()
	nonce := tc.State(parent.Root).GetNonce(tc.Sender)
	to := common.HexToAddress("0x1234")
	tx := signTx(t, tc, tc.Config, &types.DynamicFeeTx{ChainID: tc.Config.ChainID, Nonce: nonce, GasTipCap: common.Big1,
		GasFeeCap: big.NewInt(params.GWei * 100), Gas: 20000, To: &to})
	block := types.NewBlock(childHeader(tc.Config, parent), &types.Body{Transactions: types.Transactions{tx}}, nil, trie.NewStackTrie(nil))
	want := "invalid block: tx 0 [" + tx.Hash().Hex()[2:] + "]: intrinsic gas too low: have 20000, want 21000"
	for _, parallel := range []int{64, 0} {
		ex, ch := newExecutor(t, tc.Config, &testutil.Backend{C: tc})
		ex.PrefetchParallel = parallel
		ch.AddHeader(parent)
		_, err := ex.ExecuteBlock(context.Background(), block, parent)
		var ib *InvalidBlockError
		if !errors.As(err, &ib) || !errors.Is(err, core.ErrIntrinsicGas) {
			t.Fatalf("prefetch %d: err %v, want an invalid block error wrapping %v", parallel, err, core.ErrIntrinsicGas)
		}
		if err.Error() != want {
			t.Fatalf("prefetch %d: err %q, want %q", parallel, err, want)
		}
	}
}

// TestAccessListTransactionsValidate executes legacy-priced and dynamic-fee
// transactions that carry access lists.
func TestAccessListTransactionsValidate(t *testing.T) {
	tc := testutil.NewChain(2)
	be := &testutil.Backend{C: tc}
	ex, ch := newExecutor(t, tc.Config, be)
	parentBlock := tc.Blocks[len(tc.Blocks)-1]
	parent := parentBlock.Header()
	ch.AddHeader(parent)
	slot := common.BigToHash(big.NewInt(5))
	al := types.AccessList{{Address: tc.Store, StorageKeys: []common.Hash{slot}}}
	signer := types.LatestSigner(tc.Config)
	blocks, _ := core.GenerateChain(tc.Config, parentBlock, ex.engine, tc.DB, 1, func(i int, b *core.BlockGen) {
		price := new(big.Int).Mul(b.BaseFee(), big.NewInt(2))
		for _, txdata := range []types.TxData{
			&types.AccessListTx{ChainID: tc.Config.ChainID, Nonce: b.TxNonce(tc.Sender), GasPrice: price, Gas: 100000, To: &tc.Store,
				Data: slot.Bytes(), AccessList: al},
			&types.DynamicFeeTx{ChainID: tc.Config.ChainID, Nonce: b.TxNonce(tc.Sender) + 1, GasTipCap: common.Big1, GasFeeCap: price,
				Gas: 100000, To: &tc.Store, Data: testutil.StoreCall(slot, common.HexToHash("0x99")), AccessList: al},
			&types.LegacyTx{Nonce: b.TxNonce(tc.Sender) + 2, GasPrice: price, Gas: 21000, To: &tc.Sender},
		} {
			tx, err := types.SignNewTx(tc.Key, signer, txdata)
			if err != nil {
				t.Fatal(err)
			}
			b.AddTx(tx)
		}
	})
	b := blocks[0]
	res, err := ex.ExecuteBlock(context.Background(), b, parent)
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(b, res); err != nil {
		t.Fatal(err)
	}
	if len(res.Receipts) != 3 {
		t.Fatalf("%d receipts, want 3", len(res.Receipts))
	}
	for i, r := range res.Receipts {
		if r.Status != types.ReceiptStatusSuccessful {
			t.Fatalf("tx %d failed", i)
		}
	}
	if got := res.State.GetState(tc.Store, slot); got != common.HexToHash("0x99") {
		t.Fatalf("slot 5 = %x, want 0x99", got)
	}
}

// TestUndecodableStateFailsExecution returns the state error when the
// parent state cannot be decoded: for a withdrawal read and for hashing an
// untouched state.
func TestUndecodableStateFailsExecution(t *testing.T) {
	tc := testutil.NewChain(1)
	kv := memorydb.New()
	ex, ch := newExecutorKV(t, tc.Config, &testutil.Backend{C: tc}, kv)
	parent := headerWithRoot(tc.Blocks[0].Header(), undecodableRoot(kv))
	ch.AddHeader(parent)

	ws := []*types.Withdrawal{{Index: 1, Validator: 1, Address: tc.Sender, Amount: 1}}
	block := types.NewBlock(childHeader(tc.Config, parent), &types.Body{Withdrawals: ws}, nil, trie.NewStackTrie(nil))
	res, err := ex.ExecuteBlock(context.Background(), block, parent)
	if err == nil || res != nil {
		t.Fatalf("execution on undecodable state = %v, %v; want an error", res, err)
	}
	if want := stateErr(t, tc.Sender, parent.Root); err.Error() != want {
		t.Fatalf("err %q, want %q", err, want)
	}

	empty := types.NewBlock(childHeader(tc.Config, parent), &types.Body{Withdrawals: []*types.Withdrawal{}}, nil, trie.NewStackTrie(nil))
	res, err = ex.ExecuteBlock(context.Background(), empty, parent)
	if err == nil || res != nil {
		t.Fatalf("execution on undecodable state = %v, %v; want an error", res, err)
	}
	if want := decodeErr(t, parent.Root); err.Error() != want {
		t.Fatalf("err %q, want %q", err, want)
	}
}

// decodeErr is the error opening a trie at the undecodable root.
func decodeErr(t *testing.T, root common.Hash) string {
	t.Helper()
	kv := memorydb.New()
	undecodableRoot(kv)
	_, err := state.NewDatabase(triedbOf(kv), nil).OpenTrie(root)
	if err == nil {
		t.Fatal("undecodable root opened")
	}
	return err.Error()
}

// stateErr is the StateDB error for reading addr at the undecodable root.
func stateErr(t *testing.T, addr common.Address, root common.Hash) string {
	t.Helper()
	return fmt.Sprintf("getStateObject (%x) error: %s", addr, decodeErr(t, root))
}

// TestBuildEmptyOptions applies the requested gas limit and builds an empty
// withdrawals list when none is given.
func TestBuildEmptyOptions(t *testing.T) {
	tc := testutil.NewChain(1)
	ex, ch := newExecutor(t, tc.Config, &testutil.Backend{C: tc})
	head := tc.Blocks[0].Header()
	ch.AddHeader(head)
	b, err := ex.BuildEmpty(context.Background(), BuildArgs{Parent: head, Timestamp: head.Time + 10, GasLimit: 60_000_000})
	if err != nil {
		t.Fatal(err)
	}
	if want := core.CalcGasLimit(head.GasLimit, 60_000_000); b.GasLimit() != want || want == head.GasLimit {
		t.Fatalf("gas limit %d, want %d (parent %d)", b.GasLimit(), want, head.GasLimit)
	}
	if h := b.Header().WithdrawalsHash; h == nil || *h != types.EmptyWithdrawalsHash {
		t.Fatalf("withdrawals hash %v, want %x", h, types.EmptyWithdrawalsHash)
	}
	if b.Root() != head.Root {
		t.Fatalf("empty payload root %x, want the parent root %x", b.Root(), head.Root)
	}
}

// TestBuildEmptyRejectsCancun refuses to build a Cancun payload.
func TestBuildEmptyRejectsCancun(t *testing.T) {
	tc := testutil.NewChain(1)
	cfg := *tc.Config
	zero := uint64(0)
	cfg.CancunTime = &zero
	ex, _ := newExecutor(t, &cfg, &testutil.Backend{C: tc})
	head := tc.Blocks[0].Header()
	b, err := ex.BuildEmpty(context.Background(), BuildArgs{Parent: head, Timestamp: head.Time + 10})
	if b != nil || err == nil || err.Error() != "payload building is only implemented up to Shanghai" {
		t.Fatalf("build = %v, %v; want the Shanghai-only error", b, err)
	}
}

// TestBuildEmptyFailures returns fetch and state errors and no block.
func TestBuildEmptyFailures(t *testing.T) {
	tc := testutil.NewChain(1)
	head := tc.Blocks[0].Header()
	ws := []*types.Withdrawal{{Index: 1, Validator: 1, Address: tc.Sender, Amount: 1}}

	ex, ch := newExecutor(t, tc.Config, &testutil.Backend{C: tc, Corrupt: true})
	ch.AddHeader(head)
	b, err := ex.BuildEmpty(context.Background(), BuildArgs{Parent: head, Timestamp: head.Time + 10, Withdrawals: ws})
	if b != nil || err == nil {
		t.Fatalf("build on corrupted proofs = %v, %v; want an error", b, err)
	}

	kv := memorydb.New()
	ex, ch = newExecutorKV(t, tc.Config, &testutil.Backend{C: tc}, kv)
	bad := headerWithRoot(head, undecodableRoot(kv))
	ch.AddHeader(bad)
	b, err = ex.BuildEmpty(context.Background(), BuildArgs{Parent: bad, Timestamp: bad.Time + 10})
	if b != nil || err == nil || err.Error() != decodeErr(t, bad.Root) {
		t.Fatalf("build on undecodable state = %v, %v; want %q", b, err, decodeErr(t, bad.Root))
	}
}

// TestCallFailures covers message errors, upstream errors, state errors and
// cancellation.
func TestCallFailures(t *testing.T) {
	tc := testutil.NewChain(2)
	head, _ := headState(tc)

	t.Run("intrinsic gas", func(t *testing.T) {
		ex, ch := newExecutor(t, tc.Config, &testutil.Backend{C: tc})
		ch.AddHeader(head)
		msg := callMsg(tc.Sender, tc.Store, nil)
		msg.GasLimit = 1000
		res, err := ex.Call(context.Background(), head, msg, nil)
		if res != nil || !errors.Is(err, core.ErrIntrinsicGas) {
			t.Fatalf("call = %v, %v; want %v", res, err, core.ErrIntrinsicGas)
		}
		if want := "intrinsic gas too low: have 1000, want 21000"; err.Error() != want {
			t.Fatalf("err %q, want %q", err, want)
		}
	})

	t.Run("corrupted proofs", func(t *testing.T) {
		ex, ch := newExecutor(t, tc.Config, &testutil.Backend{C: tc, Corrupt: true})
		ch.AddHeader(head)
		res, err := ex.Call(context.Background(), head, callMsg(tc.Sender, tc.Store, nil), nil)
		if res != nil || err == nil {
			t.Fatalf("call on corrupted proofs = %v, %v; want an error", res, err)
		}
	})

	t.Run("undecodable state", func(t *testing.T) {
		kv := memorydb.New()
		ex, _ := newExecutorKV(t, tc.Config, &testutil.Backend{C: tc}, kv)
		bad := headerWithRoot(head, undecodableRoot(kv))
		res, err := ex.Call(context.Background(), bad, callMsg(tc.Sender, tc.Store, nil), nil)
		want := stateErr(t, tc.Sender, bad.Root)
		if res != nil || err == nil || err.Error() != want {
			t.Fatalf("call = %v, %v; want %q", res, err, want)
		}
	})

	t.Run("cancelled on verified state", func(t *testing.T) {
		ex, ch := newExecutor(t, tc.Config, &testutil.Backend{C: tc})
		ch.AddHeader(head)
		msg := callMsg(tc.Sender, tc.Store, common.BigToHash(big.NewInt(1)).Bytes())
		if _, err := ex.Call(context.Background(), head, msg, nil); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		res, err := ex.Call(ctx, head, msg, nil)
		if res != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("call = %v, %v; want %v", res, err, context.Canceled)
		}
	})

	t.Run("deadline stops a running call", func(t *testing.T) {
		ex, ch := newExecutor(t, tc.Config, &testutil.Backend{C: tc})
		ch.AddHeader(head)
		// Init code that loops forever: JUMPDEST PUSH1 0 JUMP.
		msg := &core.Message{
			From: tc.Sender, Value: new(big.Int), GasLimit: 1 << 62,
			GasPrice: new(big.Int), GasFeeCap: new(big.Int), GasTipCap: new(big.Int),
			Data: []byte{0x5b, 0x60, 0x00, 0x56}, SkipNonceChecks: true, SkipFromEOACheck: true,
		}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		res, err := ex.Call(ctx, head, msg, nil)
		if res != nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("call = %v, %v; want %v", res, err, context.DeadlineExceeded)
		}
		if el := time.Since(start); el > 10*time.Second {
			t.Fatalf("call ran %s after the deadline", el)
		}
	})
}

// TestEstimateGasUndecodableState returns the state error and no estimate.
func TestEstimateGasUndecodableState(t *testing.T) {
	tc := testutil.NewChain(1)
	kv := memorydb.New()
	ex, _ := newExecutorKV(t, tc.Config, &testutil.Backend{C: tc}, kv)
	bad := headerWithRoot(tc.Blocks[0].Header(), undecodableRoot(kv))
	gas, rev, err := ex.EstimateGas(context.Background(), bad, callMsg(tc.Sender, tc.Store, nil), 30_000_000, nil)
	want := stateErr(t, tc.Store, bad.Root)
	if gas != 0 || rev != nil || err == nil || err.Error() != want {
		t.Fatalf("estimate = %d, %x, %v; want 0, nil, %q", gas, rev, err, want)
	}
}

// TestReadState runs fn on verified state and passes its error through.
func TestReadState(t *testing.T) {
	tc := testutil.NewChain(2)
	head, full := headState(tc)
	ex, ch := newExecutor(t, tc.Config, &testutil.Backend{C: tc})
	ch.AddHeader(head)
	slot := common.BigToHash(big.NewInt(7))
	var bal, val string
	err := ex.ReadState(context.Background(), head, func(sdb *state.StateDB) error {
		bal, val = sdb.GetBalance(tc.Sender).String(), sdb.GetState(tc.Store, slot).Hex()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if bal != full.GetBalance(tc.Sender).String() || val != full.GetState(tc.Store, slot).Hex() {
		t.Fatalf("read balance %s slot %s, full state %s %s", bal, val, full.GetBalance(tc.Sender), full.GetState(tc.Store, slot).Hex())
	}

	errFn := errors.New("stop")
	calls := 0
	err = ex.ReadState(context.Background(), head, func(sdb *state.StateDB) error {
		calls++
		sdb.GetBalance(tc.Sender)
		return errFn
	})
	if !errors.Is(err, errFn) || calls != 1 {
		t.Fatalf("read = %v after %d calls; want %v after 1 call on a warm cache", err, calls, errFn)
	}
}

// TestReadStateHashesModifiedState lets fn hash a modified state; deleting
// slots needs collapse siblings, which later rounds fetch.
func TestReadStateHashesModifiedState(t *testing.T) {
	tc := testutil.NewChain(2)
	head, full := headState(tc)
	ex, ch := newExecutor(t, tc.Config, &testutil.Backend{C: tc})
	ch.AddHeader(head)
	var root common.Hash
	err := ex.ReadState(context.Background(), head, func(sdb *state.StateDB) error {
		for i := int64(1); i <= 40; i++ {
			sdb.SetState(tc.Store, common.BigToHash(big.NewInt(i)), common.Hash{})
		}
		root = sdb.IntermediateRoot(true)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 40; i++ {
		full.SetState(tc.Store, common.BigToHash(big.NewInt(i)), common.Hash{})
	}
	if want := full.IntermediateRoot(true); root != want {
		t.Fatalf("root %x, full-state root %x", root, want)
	}
}

// TestReadStateUndecodableState returns the state error instead of the
// result of fn.
func TestReadStateUndecodableState(t *testing.T) {
	tc := testutil.NewChain(1)
	kv := memorydb.New()
	ex, _ := newExecutorKV(t, tc.Config, &testutil.Backend{C: tc}, kv)
	bad := headerWithRoot(tc.Blocks[0].Header(), undecodableRoot(kv))
	err := ex.ReadState(context.Background(), bad, func(sdb *state.StateDB) error {
		sdb.GetBalance(tc.Sender)
		return errors.New("fn error")
	})
	want := stateErr(t, tc.Sender, bad.Root)
	if err == nil || err.Error() != want {
		t.Fatalf("read err %v, want %q", err, want)
	}
}

// pragueConfig is the test config with Cancun and Prague active.
func pragueConfig(tc *testutil.Chain) *params.ChainConfig {
	cfg := *tc.Config
	zero := uint64(0)
	cfg.CancunTime, cfg.PragueTime = &zero, &zero
	cfg.BlobScheduleConfig = params.MergedTestChainConfig.BlobScheduleConfig
	return &cfg
}

func pragueBlock(cfg *params.ChainConfig, parent *types.Header, txs types.Transactions) *types.Block {
	h := childHeader(cfg, parent)
	zero := uint64(0)
	beaconRoot := common.HexToHash("0xbeac")
	h.ExcessBlobGas, h.BlobGasUsed, h.ParentBeaconRoot = &zero, &zero, &beaconRoot
	return types.NewBlock(h, &types.Body{Transactions: txs, Withdrawals: []*types.Withdrawal{}}, nil, trie.NewStackTrie(nil))
}

// TestPragueSystemCalls runs the beacon root, parent hash and request
// system calls; with no system contracts deployed they leave the state
// unchanged.
func TestPragueSystemCalls(t *testing.T) {
	tc := testutil.NewChain(1)
	cfg := pragueConfig(tc)
	ex, ch := newExecutor(t, cfg, &testutil.Backend{C: tc})
	parent := tc.Blocks[0].Header()
	ch.AddHeader(parent)
	res, err := ex.ExecuteBlock(context.Background(), pragueBlock(cfg, parent, nil), parent)
	if err != nil {
		t.Fatal(err)
	}
	if res.Root != parent.Root || res.GasUsed != 0 || len(res.Receipts) != 0 {
		t.Fatalf("result root %x gas %d receipts %d, want root %x gas 0 receipts 0", res.Root, res.GasUsed, len(res.Receipts), parent.Root)
	}
}

// TestPragueMalformedDepositRejected rejects a Prague block whose deposit
// contract emits a deposit event with malformed data.
func TestPragueMalformedDepositRejected(t *testing.T) {
	tc := testutil.NewChain(1)
	cfg := pragueConfig(tc)
	parent := tc.Blocks[0].Header()
	nonce := tc.State(parent.Root).GetNonce(tc.Sender)
	// The contract created by this transaction acts as the deposit contract.
	cfg.DepositContractAddress = crypto.CreateAddress(tc.Sender, nonce)
	ex, ch := newExecutor(t, cfg, &testutil.Backend{C: tc})
	ch.AddHeader(parent)
	topic := crypto.Keccak256Hash([]byte("DepositEvent(bytes,bytes,bytes,bytes,bytes)"))
	// Init code: LOG1(topic) with empty data, then STOP.
	initCode := append(append([]byte{0x7f}, topic.Bytes()...), 0x60, 0x00, 0x60, 0x00, 0xa1, 0x00)
	tx := signTx(t, tc, cfg, &types.DynamicFeeTx{ChainID: cfg.ChainID, Nonce: nonce, GasTipCap: common.Big1,
		GasFeeCap: big.NewInt(params.GWei * 100), Gas: 200000, Data: initCode})
	_, err := ex.ExecuteBlock(context.Background(), pragueBlock(cfg, parent, types.Transactions{tx}), parent)
	var ib *InvalidBlockError
	if !errors.As(err, &ib) {
		t.Fatalf("err %v, want an invalid block error", err)
	}
	if want := "invalid block: unable to parse deposit data: deposit wrong length: want 576, have 0"; err.Error() != want {
		t.Fatalf("err %q, want %q", err, want)
	}
}
