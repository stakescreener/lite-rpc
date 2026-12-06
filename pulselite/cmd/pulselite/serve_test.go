package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/beacon/engine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/pulsechainlite/pulselite/internal/proof"
	"github.com/pulsechainlite/pulselite/internal/testutil"
	"github.com/pulsechainlite/pulselite/internal/verified"
)

// chainUpstream serves block 1 of a generated chain, with proofs but without
// receipts, and records the transactions it is sent.
type chainUpstream struct {
	tc *testutil.Chain

	mu   sync.Mutex
	sent []common.Hash
}

func (u *chainUpstream) BlockNumber() hexutil.Uint64 { return 1 }

// upstreamGasPrice is the upstream's own gas price, to tell proxied answers
// from the node's.
var upstreamGasPrice = big.NewInt(7 * params.GWei)

func (u *chainUpstream) GasPrice() *hexutil.Big { return (*hexutil.Big)(upstreamGasPrice) }

func (u *chainUpstream) GetBalance(addr common.Address, _ rpc.BlockNumberOrHash) *hexutil.Big {
	return (*hexutil.Big)(u.tc.State(u.tc.Blocks[0].Root()).GetBalance(addr).ToBig())
}

func (u *chainUpstream) GetProof(ctx context.Context, addr common.Address, slots []common.Hash, _ json.RawMessage) (*proof.AccountResult, error) {
	res, err := (&testutil.Backend{C: u.tc}).Proofs(ctx, verified.BlockRef{Hash: u.tc.Blocks[0].Hash()},
		[]verified.ProofRequest{{Address: addr, Slots: slots}})
	if err != nil {
		return nil, err
	}
	return res[0], nil
}

func (u *chainUpstream) GetBlockByHash(h common.Hash, _ bool) (map[string]any, error) {
	b := u.tc.Blocks[0]
	if h != b.Hash() {
		return nil, errors.New("unknown block")
	}
	enc, err := json.Marshal(b.Header())
	if err != nil {
		return nil, err
	}
	var fields map[string]any
	if err := json.Unmarshal(enc, &fields); err != nil {
		return nil, err
	}
	fields["transactions"], fields["withdrawals"] = b.Transactions(), b.Withdrawals()
	return fields, nil
}

func (u *chainUpstream) GetBlockReceipts(common.Hash) ([]any, error) {
	return nil, errors.New("no receipts here")
}

func (u *chainUpstream) SendRawTransaction(raw hexutil.Bytes) (common.Hash, error) {
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil {
		return common.Hash{}, err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.sent = append(u.sent, tx.Hash())
	return tx.Hash(), nil
}

// startNode starts the node and returns the addresses of its servers by
// name. It stops the node with SIGTERM at the end of the test and checks that
// the node exits with status 0.
func startNode(t *testing.T, args ...string) map[string]string {
	t.Helper()
	cmd := command(t, append(args, "--metrics.addr", "127.0.0.1:0", "--log.level", "info")...)
	logFile := filepath.Join(t.TempDir(), "stderr")
	f, err := os.Create(logFile)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Signal(syscall.SIGTERM)
		err := cmd.Wait()
		f.Close()
		if err != nil {
			data, _ := os.ReadFile(logFile)
			t.Errorf("exit after SIGTERM: %v\n%s", err, data)
		}
	})
	started := regexp.MustCompile(`HTTP server started +server=(\w+) +addr=(127\.0\.0\.1:\d+)`)
	addrs := map[string]string{}
	for deadline := time.Now().Add(30 * time.Second); len(addrs) < 3; time.Sleep(50 * time.Millisecond) {
		data, _ := os.ReadFile(logFile)
		for _, m := range started.FindAllSubmatch(data, -1) {
			addrs[string(m[1])] = string(m[2])
		}
		if time.Now().After(deadline) {
			t.Fatalf("servers started: %v\n%s", addrs, data)
		}
	}
	return addrs
}

func dial(t *testing.T, addr string, opts ...rpc.ClientOption) *rpc.Client {
	t.Helper()
	c, err := rpc.DialOptions(context.Background(), "http://"+addr, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func getJSON(t *testing.T, url string) map[string]any {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestServesChainFromUpstream takes its head from the beacon node and
// proxies the public RPC to an upstream, and checks each result over HTTP.
func TestServesChainFromUpstream(t *testing.T) {
	tc := testutil.NewChain(1)
	block := tc.Blocks[0]
	up := &chainUpstream{tc: tc}
	srv := rpc.NewServer()
	defer srv.Stop()
	if err := srv.RegisterName("eth", up); err != nil {
		t.Fatal(err)
	}
	upHTTP := httptest.NewServer(srv)
	defer upHTTP.Close()
	beacon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/eth/v1/beacon/blinded_blocks/head" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"data":{"message":{"slot":"1","body":{"execution_payload_header":{"block_hash":"%s","block_number":"1","state_root":"%s"}}}}}`,
			block.Hash(), block.Root())
	}))
	defer beacon.Close()

	dir := t.TempDir()
	jwt, secret := writeJWT(t, dir)
	addrs := startNode(t, append(baseArgs(t, dir), "--authrpc.jwtsecret", jwt, "--beacon", beacon.URL, "--upstream", upHTTP.URL)...)

	var health map[string]any
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if health = getJSON(t, "http://"+addrs["metrics"]+"/health"); health["head"] != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no head: %v", health)
		}
	}
	if health["head"] != float64(1) || health["headHash"] != block.Hash().Hex() || health["headValidated"] != false {
		t.Fatalf("health = %v, want unvalidated head %s", health, block.Hash())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	public := dial(t, addrs["rpc"])

	// Public requests are proxied: the answers are the upstream's.
	var price hexutil.Big
	if err := public.CallContext(ctx, &price, "eth_gasPrice"); err != nil || price.ToInt().Cmp(upstreamGasPrice) != 0 {
		t.Fatalf("gas price = %s, %v; want the upstream's %s", price.ToInt(), err, upstreamGasPrice)
	}
	state := tc.State(block.Root())
	var bal hexutil.Big
	if err := public.CallContext(ctx, &bal, "eth_getBalance", tc.Sender, "latest"); err != nil {
		t.Fatal(err)
	}
	if bal.ToInt().Cmp(state.GetBalance(tc.Sender).ToBig()) != 0 {
		t.Fatalf("balance = %s, want %s", bal.ToInt(), state.GetBalance(tc.Sender))
	}
	// A batch is proxied as one request and answered in full.
	batch := []rpc.BatchElem{
		{Method: "eth_blockNumber", Result: new(hexutil.Uint64)},
		{Method: "eth_gasPrice", Result: new(hexutil.Big)},
	}
	if err := public.BatchCallContext(ctx, batch); err != nil || batch[0].Error != nil || batch[1].Error != nil {
		t.Fatalf("batch: %v, %v, %v", err, batch[0].Error, batch[1].Error)
	}
	// The status page reports the upstreams as the source, answering at the head.
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		st := getJSON(t, "http://"+addrs["rpc"]+"/api/status")
		probe, _ := st["stateProbe"].(map[string]any)
		if st["source"] == "upstream" && probe["ok"] == true {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("status %v: want source upstream with an answered probe", st)
		}
	}

	// The transaction reaches the upstream.
	tx, err := types.SignNewTx(tc.Key, types.LatestSigner(tc.Config), &types.DynamicFeeTx{
		ChainID: tc.Config.ChainID, Nonce: state.GetNonce(tc.Sender), GasTipCap: big.NewInt(params.GWei),
		GasFeeCap: big.NewInt(100 * params.GWei), Gas: 21000, To: &common.Address{1}, Value: big.NewInt(1),
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	var hash common.Hash
	if err := public.CallContext(ctx, &hash, "eth_sendRawTransaction", hexutil.Bytes(raw)); err != nil || hash != tx.Hash() {
		t.Fatalf("sent %s, %v; want %s", hash, err, tx.Hash())
	}
	up.mu.Lock()
	sent := append([]common.Hash{}, up.sent...)
	up.mu.Unlock()
	if len(sent) != 1 || sent[0] != tx.Hash() {
		t.Fatalf("upstream got %v, want %s", sent, tx.Hash())
	}

	// Receipts come from the upstream, errors included.
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		var receipts []any
		err := public.CallContext(ctx, &receipts, "eth_getBlockReceipts", block.Hash())
		if err != nil && strings.Contains(err.Error(), "no receipts here") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("receipts = %v, %v; want the upstream's error", receipts, err)
		}
	}

	// In rpc mode the engine endpoint takes a payload without validating it.
	sendEmptyPayload(t, addrs["engine"], secret, block.Header())
}

// TestP2PStateNeedsPeers reads state for a block that came through the engine
// endpoint. Without peers the read fails; it never reports a zero balance.
func TestP2PStateNeedsPeers(t *testing.T) {
	tc := testutil.NewChain(1)
	dir := t.TempDir()
	jwt, secret := writeJWT(t, dir)
	addrs := startNode(t, append(baseArgs(t, dir), "--authrpc.jwtsecret", jwt,
		"--p2p.bootnodes", loopbackBootnode(t), "--p2p.nat", "none", "--p2p.port", "0")...)
	sendEmptyPayload(t, addrs["engine"], secret, tc.Blocks[0].Header())
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	var bal *hexutil.Big
	err := dial(t, addrs["rpc"]).CallContext(ctx, &bal, "eth_getBalance", tc.Sender, "latest")
	if err == nil || bal != nil || ctx.Err() != nil {
		t.Fatalf("balance %v, err %v; want an error from the node", bal, err)
	}
}

// writeJWT writes a fixed test secret and returns its path and value.
func writeJWT(t *testing.T, dir string) (string, [32]byte) {
	t.Helper()
	var secret [32]byte
	copy(secret[:], strings.Repeat("t", 32))
	path := filepath.Join(dir, "jwt.hex")
	if err := os.WriteFile(path, []byte(common.Bytes2Hex(secret[:])), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, secret
}

// sendEmptyPayload sends a block without transactions, based on h, to the
// engine endpoint and expects SYNCING.
func sendEmptyPayload(t *testing.T, addr string, secret [32]byte, h *types.Header) {
	t.Helper()
	h = types.CopyHeader(h)
	h.WithdrawalsHash, h.TxHash = nil, types.EmptyTxsHash
	p := engine.BlockToExecutableData(types.NewBlockWithHeader(h), new(big.Int), nil, nil).ExecutionPayload
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var status engine.PayloadStatusV1
	c := dial(t, addr, rpc.WithHTTPAuth(node.NewJWTAuth(secret)))
	if err := c.CallContext(ctx, &status, "engine_newPayloadV1", p); err != nil || status.Status != engine.SYNCING {
		t.Fatalf("newPayloadV1 = %s, %v; want SYNCING", status.Status, err)
	}
}

// TestValidatorModeServesMinimalRPC answers only the minimal eth methods on
// the public endpoint.
func TestValidatorModeServesMinimalRPC(t *testing.T) {
	args := append(baseArgs(t, t.TempDir()), "--mode", "validator", "--experimental.validator")
	public := dial(t, startNode(t, upstreamArgs(t, args)...)["rpc"])
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var id hexutil.Big
	if err := public.CallContext(ctx, &id, "eth_chainId"); err != nil || id.ToInt().Int64() != 369 {
		t.Fatalf("eth_chainId = %s, %v; want 369", id.ToInt(), err)
	}
	err := public.CallContext(ctx, &id, "eth_getBalance", common.Address{}, "latest")
	if want := "the method eth_getBalance does not exist/is not available"; err == nil || err.Error() != want {
		t.Fatalf("eth_getBalance: %v, want %s", err, want)
	}
}

// TestP2PPortInUse exits with status 1 when the p2p port is taken.
func TestP2PPortInUse(t *testing.T) {
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	code, last := runBin(t, append(baseArgs(t, t.TempDir()), "--p2p.nat", "none",
		"--p2p.bootnodes", loopbackBootnode(t), "--p2p.port", fmt.Sprint(ln.Addr().(*net.TCPAddr).Port))...)
	if code != 1 || !strings.HasPrefix(last, "fatal: start p2p: ") {
		t.Fatalf("exit %d, %q; want exit 1 and a p2p start error", code, last)
	}
}
