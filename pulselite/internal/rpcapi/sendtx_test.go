package rpcapi

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/pulsechainlite/pulselite/internal/chain"
	"github.com/pulsechainlite/pulselite/internal/exec"
	"github.com/pulsechainlite/pulselite/internal/testutil"
	"github.com/pulsechainlite/pulselite/internal/verified"
)

// sendTxSetup serves eth over be and counts the transactions handed to SendTx.
func sendTxSetup(t *testing.T, tc *testutil.Chain, be verified.Backend, sent *[]*types.Transaction) *rpc.Client {
	t.Helper()
	ch, err := chain.Open("", tc.Config, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	ch.AddHeader(tc.Genesis.Header())
	for i, b := range tc.Blocks {
		ch.AddBlock(b)
		ch.SetReceipts(b.Hash(), tc.Receipts[i])
	}
	if _, err := ch.SetHead(tc.Blocks[len(tc.Blocks)-1].Hash()); err != nil {
		t.Fatal(err)
	}
	src := verified.NewSource(memorydb.New(), be, ch)
	ex := exec.New(tc.Config, src, ch, 40)
	srv := rpc.NewServer()
	srv.RegisterName("eth", NewEthAPI(&Backend{Chain: ch, Exec: ex, GasCap: 50_000_000, StateWindow: 120,
		SendTx: func(_ context.Context, tx *types.Transaction) error {
			*sent = append(*sent, tx)
			return nil
		}}))
	t.Cleanup(srv.Stop)
	c := rpc.DialInProc(srv)
	t.Cleanup(c.Close)
	return c
}

func sendTx(t *testing.T, c *rpc.Client, tc *testutil.Chain, nonce uint64) (common.Hash, error) {
	t.Helper()
	tx, err := types.SignNewTx(tc.Key, types.LatestSigner(tc.Config), &types.DynamicFeeTx{
		ChainID: tc.Config.ChainID, Nonce: nonce, GasTipCap: big.NewInt(1),
		GasFeeCap: big.NewInt(1000 * params.GWei), Gas: 21000, To: &common.Address{1},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := tx.MarshalBinary()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var h common.Hash
	err = c.CallContext(ctx, &h, "eth_sendRawTransaction", hexutil.Bytes(raw))
	return h, err
}

// The nonce and balance checks must run before a transaction is broadcast.
// When the sender's state cannot be read, the call fails and nothing is sent.
func TestSendRawTxRefusedWhenStateUnreadable(t *testing.T) {
	tc := testutil.NewChain(3)
	var sent []*types.Transaction
	c := sendTxSetup(t, tc, &testutil.Backend{C: tc, Corrupt: true}, &sent)
	// Nonce 0 is stale: the sender sent transactions in every block.
	h, err := sendTx(t, c, tc, 0)
	t.Logf("eth_sendRawTransaction: hash=%x err=%v broadcasts=%d", h, err, len(sent))
	if len(sent) != 0 {
		t.Fatalf("stale nonce %d broadcast without a nonce/balance check (%d SendTx calls)", sent[0].Nonce(), len(sent))
	}
	// The error must say the node could not check the transaction, so a
	// caller does not read the upstream's "rejected" as a verdict on it.
	if err == nil || !strings.HasPrefix(err.Error(), "cannot check sender state: ") {
		t.Fatalf("want a wrapped state read error, got %v", err)
	}
}

// Control: with readable state the same stale transaction is refused by the
// nonce check, and a transaction with the next nonce is broadcast.
func TestSendRawTxCheckedAgainstHeadState(t *testing.T) {
	tc := testutil.NewChain(3)
	var sent []*types.Transaction
	c := sendTxSetup(t, tc, &testutil.Backend{C: tc}, &sent)
	if _, err := sendTx(t, c, tc, 0); err == nil || !strings.Contains(err.Error(), "nonce too low") {
		t.Fatalf("stale nonce: want nonce too low, got %v", err)
	}
	if len(sent) != 0 {
		t.Fatal("stale nonce broadcast")
	}
	var next hexutil.Uint64
	if err := c.CallContext(context.Background(), &next, "eth_getTransactionCount", tc.Sender, "latest"); err != nil {
		t.Fatal(err)
	}
	if _, err := sendTx(t, c, tc, uint64(next)); err != nil {
		t.Fatalf("next nonce %d: %v", next, err)
	}
	if len(sent) != 1 {
		t.Fatalf("next nonce: %d broadcasts, want 1", len(sent))
	}
}
