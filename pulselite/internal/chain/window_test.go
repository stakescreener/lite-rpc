package chain

import (
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// addAll stores the blocks and makes the last one the head.
func addAll(t *testing.T, c *Chain, blocks []*types.Block) ReorgResult {
	t.Helper()
	for _, b := range blocks {
		c.AddBlock(b)
	}
	res, err := c.SetHead(blocks[len(blocks)-1].Hash())
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestOpenPathIsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := Open(path, params.MergedTestChainConfig, Windows{}); err == nil {
		c.Close()
		t.Fatal("opened a window on a regular file")
	}
}

func TestConfig(t *testing.T) {
	if c := open(t, ""); c.Config() != params.MergedTestChainConfig {
		t.Fatal("Config does not return the configuration passed to Open")
	}
}

// A damaged header record is skipped; the rest of the window still loads.
func TestLoadSkipsDamagedHeader(t *testing.T) {
	dir := t.TempDir()
	c := open(t, dir)
	blocks := mkChain(genesis(), 3, 'a', false)
	addAll(t, c, blocks)
	c.SetSafe(blocks[1].Hash())
	if err := c.db.Put(numKey(prefixHeader, blocks[0].Hash()), []byte{0x01}); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	c = open(t, dir)
	defer c.Close()
	if c.Header(blocks[0].Hash()) != nil {
		t.Fatal("damaged header loaded")
	}
	if h := c.Head(); h == nil || h.Hash() != blocks[2].Hash() {
		t.Fatalf("head = %v, want block 3", h)
	}
	if h := c.Safe(); h == nil || h.Hash() != blocks[1].Hash() {
		t.Fatalf("safe = %v, want block 2", h)
	}
	if low := c.LowestCanonical(); low != 2 {
		t.Fatalf("lowest canonical = %d, want 2", low)
	}
}

func TestZeroHashKeepsPointers(t *testing.T) {
	c := open(t, "")
	b := mkChain(genesis(), 1, 'a', false)[0]
	c.AddBlock(b)
	c.SetSafe(b.Hash())
	c.SetFinalized(b.Hash())
	c.SetSafe(common.Hash{})
	c.SetFinalized(common.Hash{})
	if h := c.Safe(); h == nil || h.Hash() != b.Hash() {
		t.Fatalf("safe = %v, want it unchanged", h)
	}
	if h := c.Finalized(); h == nil || h.Hash() != b.Hash() {
		t.Fatalf("finalized = %v, want it unchanged", h)
	}
}

func TestBlockNeedsHeaderAndBody(t *testing.T) {
	c := open(t, "")
	b := mkChain(genesis(), 1, 'a', true)[0]
	if c.Block(b.Hash()) != nil {
		t.Fatal("got a block without a header")
	}
	c.AddHeader(b.Header())
	if c.Block(b.Hash()) != nil {
		t.Fatal("got a block without a body")
	}
	c.AddBlock(b)
	if got := c.Block(b.Hash()); got == nil || got.Hash() != b.Hash() || len(got.Transactions()) != 1 {
		t.Fatalf("got block %v, want the stored block", got)
	}
}

// A damaged body reads as missing, and the head can still move to its block.
func TestDamagedBody(t *testing.T) {
	c := open(t, "")
	b := mkChain(genesis(), 1, 'a', true)[0]
	c.AddBlock(b)
	if err := c.db.Put(numKey(prefixBody, b.Hash()), []byte{0x01}); err != nil {
		t.Fatal(err)
	}
	if c.Body(b.Hash()) != nil {
		t.Fatal("damaged body returned")
	}
	if _, err := c.SetHead(b.Hash()); err != nil {
		t.Fatal(err)
	}
	if h := c.Head(); h == nil || h.Hash() != b.Hash() {
		t.Fatalf("head = %v, want the block with the damaged body", h)
	}
	if _, ok := c.TxLookup(b.Transactions()[0].Hash()); ok {
		t.Fatal("transaction of a damaged body indexed")
	}
}

func TestReceiptsUnavailable(t *testing.T) {
	b := mkChain(genesis(), 1, 'a', true)[0]
	receipt := &types.Receipt{Status: types.ReceiptStatusSuccessful, CumulativeGasUsed: 21000}
	for _, tc := range []struct {
		name  string
		setup func(c *Chain) error
	}{
		{"damaged record", func(c *Chain) error {
			c.AddBlock(b)
			return c.db.Put(numKey(prefixReceipts, b.Hash()), []byte{0x01})
		}},
		{"no body", func(c *Chain) error {
			c.AddHeader(b.Header())
			return c.SetReceipts(b.Hash(), types.Receipts{receipt})
		}},
		{"more receipts than transactions", func(c *Chain) error {
			c.AddBlock(b)
			return c.SetReceipts(b.Hash(), types.Receipts{receipt, receipt})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := open(t, "")
			if err := tc.setup(c); err != nil {
				t.Fatal(err)
			}
			if !c.HasReceipts(b.Hash()) {
				t.Fatal("receipts record not stored")
			}
			if got := c.Receipts(b.Hash()); got != nil {
				t.Fatalf("got %d receipts, want none", len(got))
			}
		})
	}
}

// After the store closes, SetReceipts reports the failed write. SetHead only
// logs it, so the head in memory still moves.
func TestWritesAfterClose(t *testing.T) {
	c := open(t, "")
	b := mkChain(genesis(), 1, 'a', false)[0]
	c.AddBlock(b)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.SetReceipts(b.Hash(), nil); err == nil {
		t.Fatal("SetReceipts on a closed store returned no error")
	}
	if _, err := c.SetHead(b.Hash()); err != nil {
		t.Fatal(err)
	}
	if h := c.Head(); h == nil || h.Hash() != b.Hash() {
		t.Fatalf("head = %v, want block 1", h)
	}
}

func TestSetHeadUnknown(t *testing.T) {
	c := open(t, "")
	blocks := mkChain(genesis(), 1, 'a', false)
	addAll(t, c, blocks)
	if _, err := c.SetHead(common.Hash{1}); !errors.Is(err, ErrUnknownHead) {
		t.Fatalf("err = %v, want ErrUnknownHead", err)
	}
	if c.Head().Hash() != blocks[0].Hash() {
		t.Fatal("an unknown head moved the head")
	}
}

// A head that does not link to the old chain removes the old canonical blocks
// and their transactions.
func TestSetHeadAcrossGap(t *testing.T) {
	c := open(t, "")
	all := mkChain(genesis(), 10, 'a', true)
	addAll(t, c, all[:3])
	res := addAll(t, c, all[7:])
	if res.GapBottom != 8 {
		t.Fatalf("gap bottom = %d, want 8", res.GapBottom)
	}
	for _, b := range all[:3] {
		if _, ok := c.CanonicalHash(b.NumberU64()); ok {
			t.Fatalf("block %d below the gap is still canonical", b.NumberU64())
		}
		if _, ok := c.TxLookup(b.Transactions()[0].Hash()); ok {
			t.Fatalf("transaction of block %d below the gap is still indexed", b.NumberU64())
		}
	}
	// The log window reaches block 0, but the linked chain starts at block 8.
	if low := c.LowestBodies(); low != 8 {
		t.Fatalf("lowest bodies = %d, want 8", low)
	}
}

// Ancestors stored after the head become canonical, with their transactions,
// when the same head is set again.
func TestBackfillLinksBodies(t *testing.T) {
	c := open(t, "")
	all := mkChain(genesis(), 8, 'a', true)
	addAll(t, c, all[4:])
	if low := c.LowestCanonical(); low != 5 {
		t.Fatalf("lowest canonical = %d, want 5", low)
	}
	c.AddBlock(all[2])
	c.AddBlock(all[3])
	if _, err := c.SetHead(all[7].Hash()); err != nil {
		t.Fatal(err)
	}
	if low := c.LowestCanonical(); low != 3 {
		t.Fatalf("lowest canonical = %d, want 3", low)
	}
	for _, b := range all[2:4] {
		if loc, ok := c.TxLookup(b.Transactions()[0].Hash()); !ok || loc.BlockHash != b.Hash() {
			t.Fatalf("transaction of backfilled block %d: %+v %v", b.NumberU64(), loc, ok)
		}
	}
}

func TestReorgWithoutBodies(t *testing.T) {
	c := open(t, "")
	main := mkChain(genesis(), 3, 'a', false)
	fork := mkChain(main[0].Header(), 2, 'b', false)
	for _, b := range append(main, fork...) {
		c.AddHeader(b.Header())
	}
	if _, err := c.SetHead(main[2].Hash()); err != nil {
		t.Fatal(err)
	}
	res, err := c.SetHead(fork[1].Hash())
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsReorg || res.Ancestor != 1 || res.Dropped != 2 || res.Added != 2 {
		t.Fatalf("unexpected reorg result %+v", res)
	}
	if !c.IsCanonical(fork[1].Hash()) || c.IsCanonical(main[2].Hash()) {
		t.Fatal("canonical chain did not move to the fork")
	}
}

// A header whose number skips its parent's next number leaves no old block
// canonical at the skipped number.
func TestSetHeadSkippedNumber(t *testing.T) {
	c := open(t, "")
	main := mkChain(genesis(), 3, 'a', false)
	addAll(t, c, main)
	h := mkChain(main[0].Header(), 1, 'b', false)[0].Header()
	h.Number = big.NewInt(3)
	c.AddHeader(h)
	res, err := c.SetHead(h.Hash())
	if err != nil {
		t.Fatal(err)
	}
	if res.Dropped != 2 {
		t.Fatalf("dropped = %d, want 2", res.Dropped)
	}
	if _, ok := c.CanonicalHash(2); ok {
		t.Fatal("block 2 of the old chain is still canonical")
	}
}

// Pruning a validated block also removes its valid mark from disk.
func TestPruneRemovesValidMark(t *testing.T) {
	dir := t.TempDir()
	c := open(t, dir)
	blocks := mkChain(genesis(), 302, 'a', false)
	addAll(t, c, blocks[:1])
	c.MarkValid(blocks[0].Hash())
	addAll(t, c, blocks[1:])
	if c.Header(blocks[0].Hash()) != nil || c.IsValid(blocks[0].Hash()) {
		t.Fatal("block 1 not pruned")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	c = open(t, dir)
	defer c.Close()
	if c.IsValid(blocks[0].Hash()) {
		t.Fatal("the valid mark of a pruned block is still on disk")
	}
}
