package exec

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/pulsechainlite/pulselite/internal/proof"
	"github.com/pulsechainlite/pulselite/internal/testutil"
	"github.com/pulsechainlite/pulselite/internal/verified"
)

// revertCode is runtime code that reverts with no data: PUSH1 0 PUSH1 0 REVERT.
var revertCode = []byte{0x60, 0x00, 0x60, 0x00, 0xfd}

// requestsGenesis commits a Prague genesis with alloc into a fresh cache and
// returns the cache and the genesis header. The cache holds the complete
// genesis state, so execution on top of it resolves every read locally.
func requestsGenesis(t *testing.T, cfg *params.ChainConfig, alloc types.GenesisAlloc) (*memorydb.Database, *types.Header) {
	t.Helper()
	kv := memorydb.New()
	db := rawdb.NewDatabase(kv)
	genesis := &core.Genesis{
		Config:     cfg,
		Alloc:      alloc,
		Difficulty: common.Big0,
		BaseFee:    big.NewInt(params.InitialBaseFee),
		GasLimit:   30_000_000,
	}
	block, err := genesis.Commit(db, triedb.NewDatabase(db, triedb.HashDefaults))
	if err != nil {
		t.Fatal(err)
	}
	return kv, block.Header()
}

// TestPragueRequestQueueFailures rejects a Prague block when the withdrawal
// or the consolidation queue system call reverts.
func TestPragueRequestQueueFailures(t *testing.T) {
	cfg := testutil.Config()
	zero := uint64(0)
	cfg.CancunTime, cfg.PragueTime = &zero, &zero
	cfg.BlobScheduleConfig = params.MergedTestChainConfig.BlobScheduleConfig

	for _, tc := range []struct {
		name  string
		alloc types.GenesisAlloc
	}{
		{"withdrawal queue", types.GenesisAlloc{params.WithdrawalQueueAddress: {Code: revertCode}}},
		// The withdrawal queue has no code and returns nothing, so the
		// consolidation queue call runs next.
		{"consolidation queue", types.GenesisAlloc{params.ConsolidationQueueAddress: {Code: revertCode}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kv, parent := requestsGenesis(t, cfg, tc.alloc)
			// The backend knows no blocks: every read must come from the cache.
			ex, ch := newExecutorKV(t, cfg, &testutil.Backend{C: &testutil.Chain{}}, kv)
			ch.AddHeader(parent)
			res, err := ex.ExecuteBlock(context.Background(), pragueBlock(cfg, parent, nil), parent)
			var ib *InvalidBlockError
			if res != nil || !errors.As(err, &ib) {
				t.Fatalf("execution = %v, %v; want an invalid block error", res, err)
			}
			if want := "invalid block: system call failed to execute: execution reverted"; err.Error() != want {
				t.Fatalf("err %q, want %q", err, want)
			}
		})
	}
}

// laggingBackend answers proofs for the new block from its parent state, as
// an upstream that has not imported the block yet would.
type laggingBackend struct {
	*testutil.Backend
	block, parent verified.BlockRef
}

func (b *laggingBackend) Proofs(ctx context.Context, at verified.BlockRef, reqs []verified.ProofRequest) ([]*proof.AccountResult, error) {
	if at == b.block {
		at = b.parent
	}
	return b.Backend.Proofs(ctx, at, reqs)
}

// TestPreByzantiumCollapseSiblingFetched executes a slot deletion under
// pre-Byzantium rules, which hash the state after every transaction. The
// deleted slot's branch sibling is not cached, so the transaction leaves a
// missing-node state error; the round is retried with the sibling fetched
// and the result matches full-state execution.
func TestPreByzantiumCollapseSiblingFetched(t *testing.T) {
	tc := testutil.NewChain(2)
	cfg := *tc.Config
	cfg.ByzantiumBlock, cfg.ConstantinopleBlock, cfg.PetersburgBlock, cfg.IstanbulBlock = nil, nil, nil, nil
	cfg.MuirGlacierBlock, cfg.BerlinBlock, cfg.LondonBlock = nil, nil, nil
	cfg.ArrowGlacierBlock, cfg.GrayGlacierBlock, cfg.ShanghaiTime = nil, nil, nil
	head, full := headState(tc)
	slot := common.BigToHash(big.NewInt(1))
	if full.GetState(tc.Store, slot) == (common.Hash{}) {
		t.Fatal("slot 1 is already empty at the head")
	}

	h := childHeader(&cfg, head)
	h.BaseFee = nil
	tx := signTx(t, tc, &cfg, &types.LegacyTx{Nonce: full.GetNonce(tc.Sender), GasPrice: big.NewInt(params.GWei),
		Gas: 100000, To: &tc.Store, Data: testutil.StoreCall(slot, common.Hash{})})
	txs := types.Transactions{tx}

	// Reference: the same transaction on the full parent state.
	msg, err := core.TransactionToMessage(tx, types.MakeSigner(&cfg, h.Number, h.Time), nil)
	if err != nil {
		t.Fatal(err)
	}
	var used uint64
	evm := vm.NewEVM(core.NewEVMBlockContext(h, nil, &h.Coinbase), full, &cfg, vm.Config{})
	full.SetTxContext(tx.Hash(), 0)
	receipt, err := core.ApplyTransactionWithEVM(msg, new(core.GasPool).AddGas(h.GasLimit), full, h.Number, common.Hash{}, h.Time, tx, &used, evm)
	if err != nil {
		t.Fatal(err)
	}
	h.Root, h.GasUsed = full.IntermediateRoot(true), used
	// NewBlock derives the receipt root and bloom from the receipts.
	block := types.NewBlock(h, &types.Body{Transactions: txs}, types.Receipts{receipt}, trie.NewStackTrie(nil))
	h = block.Header()
	be := &laggingBackend{Backend: &testutil.Backend{C: tc}, block: refOf(h), parent: refOf(head)}
	ex, ch := newExecutor(t, &cfg, be)
	ch.AddHeader(head)
	res, err := ex.ExecuteBlock(context.Background(), block, head)
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(block, res); err != nil {
		t.Fatal(err)
	}
	// The prefetch caches the accessed state, so the first round stops only
	// at the missing sibling and the second round completes.
	if res.Root != h.Root || res.GasUsed != used || len(res.Receipts) != 1 || res.Stats.Rounds != 2 {
		t.Fatalf("result root %x gas %d receipts %d rounds %d, want root %x gas %d receipts 1 rounds 2", res.Root, res.GasUsed, len(res.Receipts), res.Stats.Rounds, h.Root, used)
	}
}
