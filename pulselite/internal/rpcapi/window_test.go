package rpcapi

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/pulsechainlite/pulselite/internal/chain"
	"github.com/pulsechainlite/pulselite/internal/deposits"
)

// partialChain replaces the chain of e with one that holds only the given
// headers; the last one is the head.
func partialChain(t *testing.T, e *env, headers ...*types.Header) *chain.Chain {
	t.Helper()
	ch, err := chain.Open("", e.tc.Config, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range headers {
		ch.AddHeader(h)
	}
	if _, err := ch.SetHead(headers[len(headers)-1].Hash()); err != nil {
		t.Fatal(err)
	}
	e.b.Chain = ch
	return ch
}

func TestStateAtUnknownSafeBlock(t *testing.T) {
	e := newEnv(t, envOpts{})
	var bal hexutil.Big
	wantErr(t, e.call(t, &bal, "eth_getBalance", e.tc.Sender, "safe"), "safe block not known yet")
}

// Fees come from the blocks held when the window starts above genesis.
func TestFeesWindowAboveGenesis(t *testing.T) {
	gethTips(t)
	e := newEnv(t, envOpts{})
	b5, b6 := e.tc.Blocks[4].Header(), e.tc.Blocks[5].Header()
	partialChain(t, e, b5, b6)
	var tip hexutil.Big
	e.mustCall(t, &tip, "eth_maxPriorityFeePerGas")
	if tip.ToInt().Cmp(big.NewInt(params.GWei)) != 0 {
		t.Fatalf("tip = %s, want 1 gwei", tip.ToInt())
	}
	var fh feeHistoryResult
	e.mustCall(t, &fh, "eth_feeHistory", "0xa", "latest", nil)
	if fh.OldestBlock.ToInt().Uint64() != 5 || len(fh.GasUsedRatio) != 2 || len(fh.BaseFee) != 3 || fh.BaseFee[0].ToInt().Cmp(b5.BaseFee) != 0 {
		t.Fatalf("fee history = %+v, want blocks 5 and 6", fh)
	}
}

func TestFeeHistoryWithoutBaseFee(t *testing.T) {
	e := newEnv(t, envOpts{})
	old := e.tc.Blocks[4].Header()
	old.BaseFee, old.WithdrawalsHash = nil, nil
	head := e.tc.Blocks[5].Header()
	head.ParentHash = old.Hash()
	partialChain(t, e, old, head)
	var fh feeHistoryResult
	e.mustCall(t, &fh, "eth_feeHistory", "0x2", "latest", nil)
	if len(fh.BaseFee) != 3 || fh.BaseFee[0].ToInt().Sign() != 0 || fh.BaseFee[1].ToInt().Cmp(head.BaseFee) != 0 {
		t.Fatalf("base fees = %v, want 0 and then %s", fh.BaseFee, head.BaseFee)
	}
}

// A fetched receipt list that is too short gives null, not a crash.
func TestReceiptMissingFromList(t *testing.T) {
	e := newEnv(t, envOpts{})
	b := e.tc.Blocks[0]
	ch := partialChain(t, e, b.Header())
	ch.AddBlock(b)
	fetched := 0
	e.b.FetchReceipts = func(context.Context, common.Hash) (types.Receipts, error) {
		fetched++
		return types.Receipts{}, nil
	}
	got := map[string]any{"stale": true}
	e.mustCall(t, &got, "eth_getTransactionReceipt", b.Transactions()[0].Hash())
	if got != nil || fetched != 1 {
		t.Fatalf("receipt = %v after %d fetches, want null after 1", got, fetched)
	}
}

func TestSendRawTransactionUnsigned(t *testing.T) {
	e := newEnv(t, envOpts{})
	e.b.SendTx = func(context.Context, *types.Transaction) error {
		t.Error("unsigned transaction sent")
		return nil
	}
	raw, err := types.NewTx(&types.DynamicFeeTx{ChainID: e.tc.Config.ChainID, GasTipCap: new(big.Int),
		GasFeeCap: big.NewInt(params.GWei), Gas: 21000, To: &addrA, Value: new(big.Int)}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	var hash common.Hash
	wantErr(t, e.call(t, &hash, "eth_sendRawTransaction", hexutil.Bytes(raw)), types.ErrInvalidSig.Error())
}

func TestGetLogsOutsideChain(t *testing.T) {
	e := newEnv(t, envOpts{})
	b5, b6 := e.tc.Blocks[4].Header(), e.tc.Blocks[5].Header()
	partialChain(t, e, b5, b6)
	_, err := getLogs(t, e, map[string]any{"fromBlock": "earliest"})
	wantErr(t, err, "unknown block tag")

	// A number without a canonical block inside the window.
	skip := types.CopyHeader(b6)
	skip.ParentHash = e.tc.Blocks[3].Hash()
	partialChain(t, e, e.tc.Blocks[3].Header(), skip)
	_, err = getLogs(t, e, map[string]any{"fromBlock": "0x4"})
	wantErr(t, err, fmt.Sprintf("block #5: %v", ErrNotInWindow))
}

// Inside its coverage the deposit history answers the consensus client, not
// the receipts. Here only the deposit history holds the log.
func TestEngineDepositLogsCovered(t *testing.T) {
	e, _ := logsEnv(t, 1024)
	db := memorydb.New()
	if err := db.Put([]byte("meta"), []byte(`{"Top":4,"Low":1,"Done":true}`)); err != nil {
		t.Fatal(err)
	}
	enc, err := json.Marshal(&types.Log{Address: deposits.Contract, Topics: []common.Hash{deposits.Topic}, Data: []byte{1}, BlockNumber: 2})
	if err != nil {
		t.Fatal(err)
	}
	// The key is "l", the block number and the log index.
	key := append(binary.BigEndian.AppendUint64([]byte("l"), 2), 0, 0, 0, 0)
	if err := db.Put(key, enc); err != nil {
		t.Fatal(err)
	}
	e.b.Engine = true
	e.b.Deposits = deposits.New(nil, e.b.Chain, db)
	got, err := getLogs(t, e, map[string]any{"fromBlock": "0x1", "address": deposits.Contract})
	if err != nil || len(got) != 1 || got[0] != (logKey{2, deposits.Contract, deposits.Topic}) {
		t.Fatalf("deposit logs = %v, %v; want the stored log", got, err)
	}
}
