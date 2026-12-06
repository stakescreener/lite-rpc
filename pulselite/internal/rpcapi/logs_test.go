package rpcapi

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/pulsechainlite/pulselite/internal/chain"
	"github.com/pulsechainlite/pulselite/internal/deposits"
	"github.com/pulsechainlite/pulselite/internal/testutil"
)

var (
	addrA, addrB = common.HexToAddress("0xaa"), common.HexToAddress("0xbb")
	topic1       = common.HexToHash("0x01")
	topic2       = common.HexToHash("0x02")
	topic3       = common.HexToHash("0x03")
)

// logBlocks lists, per block and transaction, the logs it emits.
var logBlocks = [][][]*types.Log{
	{{{Address: addrA, Topics: []common.Hash{topic1}}}, {{Address: addrB, Topics: []common.Hash{topic1, topic2}}}},
	{{{Address: addrA, Topics: []common.Hash{topic2}}}, nil},
	{{{Address: addrB, Topics: []common.Hash{topic3, topic1}}}, {{Address: addrA, Topics: []common.Hash{topic1, topic3}}}},
	{nil, nil},
}

// logsEnv serves a chain whose receipts carry the logs in logBlocks.
func logsEnv(t *testing.T, logsWindow uint64) (*env, []*types.Block) {
	t.Helper()
	return logsEnvWith(t, logsWindow, logBlocks)
}

// logsEnvWith serves a chain with one block per entry of spec, one
// transaction per entry of a block, emitting the listed logs.
func logsEnvWith(t *testing.T, logsWindow uint64, spec [][][]*types.Log) (*env, []*types.Block) {
	t.Helper()
	e := newEnv(t, envOpts{})
	tc := e.tc
	ch, err := chain.Open("", tc.Config, chain.Windows{Headers: 8192, Logs: logsWindow, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	parent := tc.Genesis.Header()
	ch.AddHeader(parent)
	signer := types.LatestSigner(tc.Config)
	nonce := uint64(0)
	var blocks []*types.Block
	for i, txLogs := range spec {
		h := &types.Header{
			ParentHash: parent.Hash(), Number: big.NewInt(int64(i + 1)), Difficulty: new(big.Int),
			GasLimit: 30_000_000, GasUsed: 21000 * uint64(len(txLogs)), Time: parent.Time + 10,
			BaseFee: big.NewInt(params.InitialBaseFee), WithdrawalsHash: &types.EmptyWithdrawalsHash,
		}
		var txs types.Transactions
		var receipts types.Receipts
		for j, logs := range txLogs {
			tx, err := types.SignNewTx(tc.Key, signer, &types.DynamicFeeTx{
				ChainID: tc.Config.ChainID, Nonce: nonce, GasTipCap: big.NewInt(int64(j+1) * params.GWei),
				GasFeeCap: big.NewInt(100 * params.GWei), Gas: 21000, To: &addrA,
			})
			if err != nil {
				t.Fatal(err)
			}
			nonce++
			r := &types.Receipt{Type: tx.Type(), Status: types.ReceiptStatusSuccessful,
				CumulativeGasUsed: 21000 * uint64(j+1), GasUsed: 21000, Logs: logs}
			r.Bloom = types.CreateBloom(r)
			txs = append(txs, tx)
			receipts = append(receipts, r)
		}
		b := types.NewBlock(h, &types.Body{Transactions: txs, Withdrawals: []*types.Withdrawal{}}, receipts, trie.NewStackTrie(nil))
		ch.AddBlock(b)
		if err := ch.SetReceipts(b.Hash(), receipts); err != nil {
			t.Fatal(err)
		}
		blocks = append(blocks, b)
		parent = b.Header()
	}
	if _, err := ch.SetHead(parent.Hash()); err != nil {
		t.Fatal(err)
	}
	e.b.Chain = ch
	return e, blocks
}

type logKey struct {
	block uint64
	addr  common.Address
	first common.Hash
}

func getLogs(t *testing.T, e *env, q map[string]any) ([]logKey, error) {
	t.Helper()
	var logs []*types.Log
	if err := e.call(t, &logs, "eth_getLogs", q); err != nil {
		return nil, err
	}
	out := make([]logKey, len(logs))
	for i, l := range logs {
		out[i] = logKey{l.BlockNumber, l.Address, l.Topics[0]}
	}
	return out, nil
}

func TestGetLogsFilters(t *testing.T) {
	e, blocks := logsEnv(t, 1024)
	cases := []struct {
		name string
		q    map[string]any
		want []logKey
	}{
		{"everything", map[string]any{"fromBlock": "0x1"}, []logKey{
			{1, addrA, topic1}, {1, addrB, topic1}, {2, addrA, topic2}, {3, addrB, topic3}, {3, addrA, topic1}}},
		{"one address", map[string]any{"fromBlock": "0x1", "address": addrB}, []logKey{
			{1, addrB, topic1}, {3, addrB, topic3}}},
		{"address list", map[string]any{"fromBlock": "0x1", "address": []common.Address{addrB, common.HexToAddress("0xcc")}}, []logKey{
			{1, addrB, topic1}, {3, addrB, topic3}}},
		{"first topic", map[string]any{"fromBlock": "0x1", "topics": []any{topic1}}, []logKey{
			{1, addrA, topic1}, {1, addrB, topic1}, {3, addrA, topic1}}},
		{"topic alternatives", map[string]any{"fromBlock": "0x1", "topics": []any{[]common.Hash{topic2, topic3}}}, []logKey{
			{2, addrA, topic2}, {3, addrB, topic3}}},
		{"wildcard then topic", map[string]any{"fromBlock": "0x1", "topics": []any{nil, topic1}}, []logKey{
			{3, addrB, topic3}}},
		{"null in alternatives matches any", map[string]any{"fromBlock": "0x1", "topics": []any{[]any{topic2, nil}, topic3}}, []logKey{
			{3, addrA, topic1}}},
		{"more topics than any log", map[string]any{"fromBlock": "0x1", "topics": []any{topic1, topic2, topic3}}, []logKey{}},
		{"address and topic", map[string]any{"fromBlock": "0x1", "address": addrA, "topics": []any{topic1}}, []logKey{
			{1, addrA, topic1}, {3, addrA, topic1}}},
		{"no such address", map[string]any{"fromBlock": "0x1", "address": common.HexToAddress("0xcc")}, []logKey{}},
		{"no such topic", map[string]any{"fromBlock": "0x1", "topics": []any{common.HexToHash("0x99")}}, []logKey{}},
		{"range", map[string]any{"fromBlock": "0x2", "toBlock": "0x2"}, []logKey{{2, addrA, topic2}}},
		{"toBlock past head", map[string]any{"fromBlock": "0x3", "toBlock": "0x64"}, []logKey{
			{3, addrB, topic3}, {3, addrA, topic1}}},
		{"fromBlock after toBlock", map[string]any{"fromBlock": "0x3", "toBlock": "0x2"}, []logKey{}},
		{"default range is the head", map[string]any{}, []logKey{}},
		{"tags", map[string]any{"fromBlock": "earliest", "toBlock": "latest", "address": addrB}, []logKey{
			{1, addrB, topic1}, {3, addrB, topic3}}},
		{"block hash", map[string]any{"blockHash": blocks[0].Hash()}, []logKey{{1, addrA, topic1}, {1, addrB, topic1}}},
	}
	for _, c := range cases {
		got, err := getLogs(t, e, c.q)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if len(got) != len(c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s: got %v, want %v", c.name, got, c.want)
				break
			}
		}
	}
}

func TestGetLogsErrors(t *testing.T) {
	e, _ := logsEnv(t, 2)
	unknown := common.Hash{0xaa}
	cases := []struct {
		name string
		q    map[string]any
		want string
	}{
		{"unknown block hash", map[string]any{"blockHash": unknown}, fmt.Sprintf("block %x: %v", unknown, ErrNotInWindow)},
		{"below the logs window", map[string]any{"fromBlock": "0x1"}, fmt.Sprintf("fromBlock #1: %v (logs available from #2)", ErrNotInWindow)},
		{"unknown safe block", map[string]any{"fromBlock": "safe"}, "safe block not known yet"},
		{"unknown safe toBlock", map[string]any{"fromBlock": "0x2", "toBlock": "safe"}, "safe block not known yet"},
		{"bad address", map[string]any{"address": 5}, "invalid address filter: json: cannot unmarshal number into Go value of type []common.Address"},
		{"bad topic", map[string]any{"topics": []any{5}}, "invalid topic filter: json: cannot unmarshal number into Go value of type []*common.Hash"},
	}
	for _, c := range cases {
		_, err := getLogs(t, e, c.q)
		if err == nil || err.Error() != c.want {
			t.Errorf("%s: err = %v, want %s", c.name, err, c.want)
		}
	}
	got, err := getLogs(t, e, map[string]any{"fromBlock": "0x2"})
	if err != nil || len(got) != 3 {
		t.Fatalf("logs from the window start: %v, %v", got, err)
	}
}

func TestGetLogsWithoutReceipts(t *testing.T) {
	e, blocks := logsEnv(t, 1024)
	// The header is held but its receipts are not.
	ch, err := chain.Open("", e.tc.Config, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	ch.AddHeader(e.tc.Genesis.Header())
	for _, b := range blocks {
		ch.AddBlock(b)
	}
	if _, err := ch.SetHead(blocks[len(blocks)-1].Hash()); err != nil {
		t.Fatal(err)
	}
	e.b.Chain = ch
	_, err = getLogs(t, e, map[string]any{"fromBlock": "0x1"})
	wantErr(t, err, "receipts for #1: receipts not available")
	// Blocks whose bloom cannot match are skipped without receipts.
	got, err := getLogs(t, e, map[string]any{"fromBlock": "0x4", "address": addrA})
	if err != nil || len(got) != 0 {
		t.Fatalf("block without logs: %v, %v", got, err)
	}
}

func TestGetLogsResultLimit(t *testing.T) {
	many := make([]*types.Log, maxLogs+1)
	for i := range many {
		many[i] = &types.Log{Address: addrA, Topics: []common.Hash{topic1}}
	}
	e, _ := logsEnvWith(t, 1024, [][][]*types.Log{{many[:maxLogs]}, {many[:1]}})
	got, err := getLogs(t, e, map[string]any{"fromBlock": "0x1", "toBlock": "0x1"})
	if err != nil || len(got) != maxLogs {
		t.Fatalf("%d logs, %v; want %d", len(got), err, maxLogs)
	}
	_, err = getLogs(t, e, map[string]any{"fromBlock": "0x1"})
	wantErr(t, err, fmt.Sprintf("query returned more than %d results", maxLogs))
}

func TestEngineDepositLogs(t *testing.T) {
	e, _ := logsEnv(t, 2)
	e.b.Engine = true
	e.b.Deposits = deposits.New(nil, e.b.Chain, memorydb.New())
	// Below the logs window the deposit history answers, here still empty.
	_, err := getLogs(t, e, map[string]any{"fromBlock": "0x1", "address": deposits.Contract})
	wantErr(t, err, "deposit history scan in progress: have blocks 0..0 (done=false), requested 1..4")
	// Inside the window the receipts are searched as for any address.
	got, err := getLogs(t, e, map[string]any{"fromBlock": "0x2", "address": deposits.Contract})
	if err != nil || len(got) != 0 {
		t.Fatalf("deposit logs in the window = %v, %v", got, err)
	}
	// The public endpoint never uses the deposit history.
	e.b.Engine = false
	_, err = getLogs(t, e, map[string]any{"fromBlock": "0x1", "address": deposits.Contract})
	wantErr(t, err, fmt.Sprintf("fromBlock #1: %v (logs available from #2)", ErrNotInWindow))
}

func TestMatchLog(t *testing.T) {
	l := &types.Log{Address: addrA, Topics: []common.Hash{topic1, topic2}}
	cases := []struct {
		addrs  []common.Address
		topics [][]common.Hash
		want   bool
	}{
		{nil, nil, true},
		{[]common.Address{addrB, addrA}, nil, true},
		{[]common.Address{addrB}, nil, false},
		{nil, [][]common.Hash{{topic1}}, true},
		{nil, [][]common.Hash{nil, {topic3, topic2}}, true},
		{nil, [][]common.Hash{{topic2}}, false},
		{nil, [][]common.Hash{nil, nil, nil}, false},
	}
	for i, c := range cases {
		if got := matchLog(l, c.addrs, c.topics); got != c.want {
			t.Errorf("case %d: matchLog = %v, want %v", i, got, c.want)
		}
		if c.want && !bloomMatch(types.CreateBloom(&types.Receipt{Logs: []*types.Log{l}}), c.addrs, c.topics) {
			t.Errorf("case %d: bloom does not match a matching log", i)
		}
	}
}

func TestParseFilters(t *testing.T) {
	addrs, err := parseAddresses(json.RawMessage("null"))
	if err != nil || addrs != nil {
		t.Fatalf("null address = %v, %v", addrs, err)
	}
	topics, err := parseTopics([]json.RawMessage{json.RawMessage("null"), json.RawMessage(`["` + topic1.Hex() + `",null]`), nil})
	if err != nil || len(topics) != 3 || topics[0] != nil || topics[1] != nil || topics[2] != nil {
		t.Fatalf("wildcard topics = %v, %v", topics, err)
	}
}

func TestFeeHistoryArguments(t *testing.T) {
	e := newEnv(t, envOpts{})
	var fh feeHistoryResult
	e.mustCall(t, &fh, "eth_feeHistory", "0x0", "latest", nil)
	if fh.OldestBlock.ToInt().Int64() != 6 || fh.GasUsedRatio == nil || len(fh.GasUsedRatio) != 0 || fh.BaseFee != nil || fh.Reward != nil {
		t.Fatalf("zero blocks = %+v", fh)
	}
	// The count is capped by the headers held: genesis and six blocks.
	e.mustCall(t, &fh, "eth_feeHistory", "0x2000", "latest", nil)
	if fh.OldestBlock.ToInt().Int64() != 0 || len(fh.GasUsedRatio) != 7 || len(fh.BaseFee) != 8 || fh.Reward != nil {
		t.Fatalf("all blocks = oldest %s, %d ratios, %d base fees", fh.OldestBlock.ToInt(), len(fh.GasUsedRatio), len(fh.BaseFee))
	}
	e.mustCall(t, &fh, "eth_feeHistory", 2, "0x3", nil)
	h2, h3 := e.tc.Blocks[1].Header(), e.tc.Blocks[2].Header()
	if fh.OldestBlock.ToInt().Int64() != 2 || len(fh.GasUsedRatio) != 2 ||
		fh.GasUsedRatio[0] != float64(h2.GasUsed)/float64(h2.GasLimit) || fh.BaseFee[1].ToInt().Cmp(h3.BaseFee) != 0 {
		t.Fatalf("blocks 2-3 = %+v", fh)
	}
	wantErr(t, e.call(t, &fh, "eth_feeHistory", "0x1", "0x64", nil), fmt.Sprintf("block #100: %v", ErrNotInWindow))
	wantErr(t, e.call(t, &fh, "eth_feeHistory", "0x1", "safe", nil), "safe block not known yet")
	wantErr(t, e.call(t, &fh, "eth_feeHistory", "0x1", "latest", []float64{101}), "invalid reward percentile 101.000000")
	wantErr(t, e.call(t, &fh, "eth_feeHistory", "0x1", "latest", []float64{-1}), "invalid reward percentile -1.000000")
	wantErr(t, e.call(t, &fh, "eth_feeHistory", "0x1", "latest", []float64{50, 10}), "invalid reward percentile: #0:50.000000 >= #1:10.000000")
}

func TestFeeHistoryRewards(t *testing.T) {
	e, _ := logsEnv(t, 1024)
	// Each block's first transaction tips 1 gwei and its second 2 gwei, each
	// using half the block's gas.
	var fh feeHistoryResult
	e.mustCall(t, &fh, "eth_feeHistory", "0x2", "0x2", []float64{0, 50, 51, 100})
	if len(fh.Reward) != 2 {
		t.Fatalf("%d reward rows, want 2", len(fh.Reward))
	}
	gwei := func(n int64) *big.Int { return big.NewInt(n * params.GWei) }
	want := []*big.Int{gwei(1), gwei(1), gwei(2), gwei(2)}
	for b, row := range fh.Reward {
		for i, r := range row {
			if r.ToInt().Cmp(want[i]) != 0 {
				t.Fatalf("block %d percentile %d: reward %s, want %s", b+1, i, r.ToInt(), want[i])
			}
		}
	}
}

func TestGasPriceSuggestion(t *testing.T) {
	gethTips(t)
	e, _ := logsEnv(t, 1024)
	head := e.b.Chain.Head()
	var tip, price hexutil.Big
	e.mustCall(t, &tip, "eth_maxPriorityFeePerGas")
	e.mustCall(t, &price, "eth_gasPrice")
	// Each of the four blocks tips 1 and 2 gwei: the 60th percentile of
	// the eight sorted tips is index 4, 2 gwei.
	if tip.ToInt().Cmp(big.NewInt(2*params.GWei)) != 0 {
		t.Fatalf("tip = %s, want 2 gwei", tip.ToInt())
	}
	if want := new(big.Int).Add(tip.ToInt(), head.BaseFee); price.ToInt().Cmp(want) != 0 {
		t.Fatalf("gas price = %s, want %s", price.ToInt(), want)
	}

	// Without any bodies the default tip is 1 gwei.
	tc := testutil.NewChain(1)
	ch, err := chain.Open("", tc.Config, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
	if err != nil {
		t.Fatal(err)
	}
	ch.AddHeader(tc.Genesis.Header())
	ch.AddHeader(tc.Blocks[0].Header())
	if _, err := ch.SetHead(tc.Blocks[0].Hash()); err != nil {
		t.Fatal(err)
	}
	e.b.Chain = ch
	e.mustCall(t, &tip, "eth_maxPriorityFeePerGas")
	if tip.ToInt().Cmp(big.NewInt(params.GWei)) != 0 {
		t.Fatalf("default tip = %s, want 1 gwei", tip.ToInt())
	}
}

func TestStorageKeyErrors(t *testing.T) {
	e := newEnv(t, envOpts{})
	var v hexutil.Bytes
	long := "1" + strings.Repeat("0", 64)
	wantErr(t, e.call(t, &v, "eth_getStorageAt", e.tc.Store, "0x"+long, "latest"), fmt.Sprintf("storage key too long: %q", long))
	wantErr(t, e.call(t, &v, "eth_getStorageAt", e.tc.Store, "0xzz", "latest"), `invalid storage key "zz": invalid hex string`)
	e.mustCall(t, &v, "eth_getStorageAt", e.tc.Store, "0x1", "latest")
	if common.BytesToHash(v) != e.tc.State(e.tc.Blocks[5].Root()).GetState(e.tc.Store, common.BigToHash(big.NewInt(1))) {
		t.Fatalf("slot 1 = %x", v)
	}
}
