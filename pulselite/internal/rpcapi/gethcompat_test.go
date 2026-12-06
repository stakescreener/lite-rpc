package rpcapi

import (
	"context"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

// eth_feeHistory refuses reward percentiles that do not strictly increase,
// with geth's error.
func TestFeeHistoryEqualPercentiles(t *testing.T) {
	_, c := setup(t)
	var fh feeHistoryResult
	err := c.CallContext(context.Background(), &fh, "eth_feeHistory", "0x4", "latest", []float64{25, 25})
	if err == nil || err.Error() != "invalid reward percentile: #0:25.000000 >= #1:25.000000" {
		t.Fatalf("equal percentiles: want geth's percentile order error, got %v", err)
	}
}

// eth_getUncleCount* answer 0 for a known block and null for an unknown one.
func TestUncleCountUnknownBlock(t *testing.T) {
	tc, c := setup(t)
	ctx := context.Background()
	for _, q := range []struct {
		method string
		arg    any
		known  bool
	}{
		{"eth_getUncleCountByBlockHash", tc.Blocks[3].Hash(), true},
		{"eth_getUncleCountByBlockHash", common.HexToHash("0x1234"), false},
		{"eth_getUncleCountByBlockNumber", "0x4", true},
		{"eth_getUncleCountByBlockNumber", "0x64", false},
	} {
		var n *hexutil.Uint
		if err := c.CallContext(ctx, &n, q.method, q.arg); err != nil {
			t.Fatalf("%s %v: %v", q.method, q.arg, err)
		}
		switch {
		case q.known && (n == nil || *n != 0):
			t.Errorf("%s %v: got %v, want 0", q.method, q.arg, n)
		case !q.known && n != nil:
			t.Errorf("%s %v: got %d, want null", q.method, q.arg, *n)
		}
	}
}

// eth_getLogs refuses a blockHash together with a block range, and more than
// four topic positions, with geth's errors.
func TestGetLogsInvalidFilters(t *testing.T) {
	tc, c := setup(t)
	ctx := context.Background()
	topic := common.HexToHash("0x01")
	for _, q := range []struct {
		filter map[string]any
		want   string
	}{
		{map[string]any{"blockHash": tc.Blocks[3].Hash(), "fromBlock": "0x1"}, "cannot specify both BlockHash and FromBlock/ToBlock, choose one or the other"},
		{map[string]any{"blockHash": tc.Blocks[3].Hash(), "toBlock": "latest"}, "cannot specify both BlockHash and FromBlock/ToBlock, choose one or the other"},
		{map[string]any{"fromBlock": "0x1", "topics": []any{topic, topic, topic, topic, topic}}, "exceed max topics"},
	} {
		var logs []any
		err := c.CallContext(ctx, &logs, "eth_getLogs", q.filter)
		if err == nil || !strings.Contains(err.Error(), q.want) {
			t.Errorf("filter %v: want %q, got %v", q.filter, q.want, err)
		}
	}
}
