package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/pulsechainlite/pulselite/internal/proof"
)

var (
	buildOnce sync.Once
	buildDir  string
	buildBin  string
	buildErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if buildDir != "" {
		os.RemoveAll(buildDir)
	}
	os.Exit(code)
}

// binary builds the command once with coverage instrumentation into a
// temporary directory outside the repository.
func binary(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		if buildDir, buildErr = os.MkdirTemp("", "capture-cover"); buildErr != nil {
			return
		}
		buildBin = filepath.Join(buildDir, "capture")
		cmd := exec.Command("go", "build", "-cover", "-o", buildBin, ".")
		cmd.Env = append(os.Environ(), "GOFLAGS=-mod=vendor", "GOPROXY=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			buildErr = fmt.Errorf("go build -cover: %v\n%s", err, out)
		}
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	return buildBin
}

// runBin runs the binary and returns its exit code, stdout and the last
// line of stderr. Coverage counters go to $CMD_GOCOVERDIR when set (so runs
// can be merged), else to a test directory.
func runBin(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	dir := os.Getenv("CMD_GOCOVERDIR")
	if dir == "" {
		dir = t.TempDir()
	}
	bin := binary(t) // built before the timeout starts
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GOCOVERDIR=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "GOCOVERDIR="+dir)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if _, ok := err.(*exec.ExitError); err != nil && !ok {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(stderr.String(), "\n"), "\n")
	return cmd.ProcessState.ExitCode(), stdout.String(), lines[len(lines)-1]
}

// TestUsageAndFlags exits 2 with the usage line without arguments or with
// an unknown flag, and 0 for -h.
func TestUsageAndFlags(t *testing.T) {
	code, _, last := runBin(t)
	if want := "usage: capture proofs|block [flags]"; code != 2 || last != want {
		t.Fatalf("no args: exit %d, %q; want exit 2, %q", code, last, want)
	}
	// Both print the flag list, which ends with the upstream default.
	want := `    	upstreams (default "https://pulsechain-rpc.publicnode.com,https://rpc.pulsechainrpc.com")`
	code, _, last = runBin(t, "proofs", "-bogus")
	if code != 2 || last != want {
		t.Fatalf("-bogus: exit %d, %q; want exit 2, %q", code, last, want)
	}
	code, _, last = runBin(t, "block", "-h")
	if code != 0 || last != want {
		t.Fatalf("-h: exit %d, %q; want exit 0, %q", code, last, want)
	}
}

// TestP2PNeedsBeaconHead fails before joining the network when the beacon
// node does not answer the head request.
func TestP2PNeedsBeaconHead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	code, _, last := runBin(t, "p2p", "-beacon", srv.URL)
	if want := "error: beacon head: beacon head: HTTP 503"; code != 1 || last != want {
		t.Fatalf("exit %d, %q; want exit 1, %q", code, last, want)
	}
}

// TestUpstreamErrors fails for an unusable upstream URL and for an unknown
// subcommand.
func TestUpstreamErrors(t *testing.T) {
	code, _, last := runBin(t, "proofs", "-upstream", "ftp://upstream.invalid")
	if want := `error: upstream upstream.invalid: no known transport for URL scheme "ftp"`; code != 1 || last != want {
		t.Fatalf("ftp: exit %d, %q; want exit 1, %q", code, last, want)
	}
	up := newUpstream(t, newPulseChain(t, 1))
	code, _, last = runBin(t, "bogus", "-upstream", up.url)
	if want := "error: unknown subcommand"; code != 1 || last != want {
		t.Fatalf("bogus: exit %d, %q; want exit 1, %q", code, last, want)
	}
}

// pulseChain is a short chain generated under the PulseChain config, one
// value transfer per block, with full state for every block.
type pulseChain struct {
	blocks []*types.Block // blocks[0] is the genesis
	tdb    *triedb.Database
	sender common.Address
}

func newPulseChain(t *testing.T, n int) *pulseChain {
	t.Helper()
	key, _ := crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	sender := crypto.PubkeyToAddress(key.PublicKey)
	genesis := &core.Genesis{
		Config:     params.PulseChainConfig,
		Alloc:      types.GenesisAlloc{sender: {Balance: big.NewInt(params.Ether)}},
		Difficulty: big.NewInt(131072),
		GasLimit:   5_000_000,
	}
	signer := types.HomesteadSigner{}
	db, blocks, _ := core.GenerateChainWithGenesis(genesis, beacon.New(ethash.NewFaker()), n, func(i int, b *core.BlockGen) {
		to := common.BigToAddress(big.NewInt(int64(0xa0 + i)))
		tx, err := types.SignTx(types.NewTransaction(b.TxNonce(sender), to, big.NewInt(1000), 21000, big.NewInt(params.GWei), nil), signer, key)
		if err != nil {
			t.Fatal(err)
		}
		b.AddTx(tx)
	})
	return &pulseChain{blocks: append([]*types.Block{genesis.ToBlock()}, blocks...), tdb: triedb.NewDatabase(db, triedb.HashDefaults), sender: sender}
}

// fakeUpstream is a JSON-RPC server over a pulseChain. Methods in fail answer
// with an error, blocks in hide are unknown, blocks in noProofs have no
// eth_getProof, and tamper rewrites the block answered for a number.
type fakeUpstream struct {
	url      string
	mu       sync.Mutex
	fail     map[string]bool
	hide     map[uint64]bool
	noProofs map[uint64]bool
	tamper   func(n uint64, fields map[string]any)
	head     uint64
}

func newUpstream(t *testing.T, c *pulseChain) *fakeUpstream {
	t.Helper()
	u := &fakeUpstream{fail: map[string]bool{}, hide: map[uint64]bool{}, noProofs: map[uint64]bool{}, head: uint64(len(c.blocks) - 1)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw json.RawMessage
		json.NewDecoder(r.Body).Decode(&raw)
		type request struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		answer := func(req request) map[string]any {
			res, err := u.answer(c, req.Method, req.Params)
			out := map[string]any{"jsonrpc": "2.0", "id": req.ID}
			if err != nil {
				out["error"] = map[string]any{"code": -32000, "message": err.Error()}
			} else {
				out["result"] = res
			}
			return out
		}
		w.Header().Set("Content-Type", "application/json")
		if len(raw) > 0 && raw[0] == '[' {
			var reqs []request
			json.Unmarshal(raw, &reqs)
			outs := make([]map[string]any, len(reqs))
			for i, req := range reqs {
				outs[i] = answer(req)
			}
			json.NewEncoder(w).Encode(outs)
			return
		}
		var req request
		json.Unmarshal(raw, &req)
		json.NewEncoder(w).Encode(answer(req))
	}))
	t.Cleanup(srv.Close)
	u.url = srv.URL
	return u
}

func (u *fakeUpstream) answer(c *pulseChain, method string, params []json.RawMessage) (any, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.fail[method] {
		return nil, fmt.Errorf("%s unavailable", method)
	}
	latest := func(i int) bool {
		// The pool probe asks for a proof at head minus 64, which underflows
		// on a short chain; it is answered at the last generated block.
		var n hexutil.Uint64
		return json.Unmarshal(params[i], &n) == nil && uint64(n) > 1<<62
	}
	number := func(i int) (uint64, error) {
		var n hexutil.Uint64
		var byHash struct{ BlockHash common.Hash }
		if json.Unmarshal(params[i], &byHash) == nil && byHash.BlockHash != (common.Hash{}) {
			n = hexutil.Uint64(len(c.blocks)) // unknown unless found
			for j, b := range c.blocks {
				// Match the header as served, so a tampered header still names its block.
				var served types.Header
				enc, _ := json.Marshal(u.block(b))
				json.Unmarshal(enc, &served)
				if b.Hash() == byHash.BlockHash || served.Hash() == byHash.BlockHash {
					n = hexutil.Uint64(j)
				}
			}
		} else if err := json.Unmarshal(params[i], &n); err != nil {
			return 0, fmt.Errorf("unknown block %s", params[i])
		}
		if uint64(n) >= uint64(len(c.blocks)) || u.hide[uint64(n)] {
			return 0, fmt.Errorf("unknown block %s", params[i])
		}
		return uint64(n), nil
	}
	switch method {
	case "eth_blockNumber":
		return hexutil.Uint64(u.head), nil
	case "web3_clientVersion":
		return "fake/v1", nil
	case "eth_getBlockByNumber":
		n, err := number(0)
		if err != nil {
			return nil, err
		}
		return u.block(c.blocks[n]), nil
	case "eth_getBlockByHash":
		var h common.Hash
		json.Unmarshal(params[0], &h)
		for _, b := range c.blocks {
			if b.Hash() == h {
				return u.block(b), nil
			}
		}
		return nil, nil
	case "eth_getProof":
		var (
			addr  common.Address
			slots []common.Hash
		)
		json.Unmarshal(params[0], &addr)
		json.Unmarshal(params[1], &slots)
		n, err := number(2)
		if latest(2) {
			n, err = uint64(len(c.blocks)-1), nil
		}
		if err != nil {
			return nil, err
		}
		if u.noProofs[n] {
			return nil, fmt.Errorf("no proofs at block %d", n)
		}
		return c.proof(c.blocks[n].Root(), addr, slots)
	case "eth_getCode":
		var addr common.Address
		json.Unmarshal(params[0], &addr)
		n, err := number(1)
		if err != nil {
			return nil, err
		}
		sdb, err := state.New(c.blocks[n].Root(), state.NewDatabase(c.tdb, nil))
		if err != nil {
			return nil, err
		}
		return hexutil.Bytes(sdb.GetCode(addr)), nil
	}
	return nil, fmt.Errorf("method %s not supported", method)
}

// set changes the upstream's answers between runs.
func (u *fakeUpstream) set(change func(u *fakeUpstream)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	change(u)
}

// errLine is the error line capture prints for msg from this upstream.
func (u *fakeUpstream) errLine(msg string) string {
	return "error: upstream " + strings.TrimPrefix(u.url, "http://") + ": " + msg
}

// block is the eth_getBlockByNumber answer with full transactions.
func (u *fakeUpstream) block(b *types.Block) map[string]any {
	enc, _ := json.Marshal(b.Header())
	var fields map[string]any
	json.Unmarshal(enc, &fields)
	fields["transactions"] = b.Transactions()
	if u.tamper != nil {
		u.tamper(b.NumberU64(), fields)
	}
	return fields
}

func prove(tr *trie.StateTrie, key []byte) []hexutil.Bytes {
	db := memorydb.New()
	tr.Prove(key, db)
	var out []hexutil.Bytes
	it := db.NewIterator(nil, nil)
	for it.Next() {
		out = append(out, common.CopyBytes(it.Value()))
	}
	it.Release()
	return out
}

// proof is the eth_getProof answer for addr at root.
func (c *pulseChain) proof(root common.Hash, addr common.Address, slots []common.Hash) (*proof.AccountResult, error) {
	tr, err := trie.NewStateTrie(trie.StateTrieID(root), c.tdb)
	if err != nil {
		return nil, err
	}
	acc, err := tr.GetAccount(addr)
	if err != nil {
		return nil, err
	}
	res := &proof.AccountResult{
		Address: addr, AccountProof: prove(tr, crypto.Keccak256(addr.Bytes())),
		Balance: (*hexutil.Big)(new(big.Int)), CodeHash: types.EmptyCodeHash, StorageHash: types.EmptyRootHash,
	}
	if acc != nil {
		res.Balance, res.Nonce = (*hexutil.Big)(acc.Balance.ToBig()), hexutil.Uint64(acc.Nonce)
		res.CodeHash, res.StorageHash = common.BytesToHash(acc.CodeHash), acc.Root
	}
	for _, s := range slots {
		// Every account of the chain has empty storage: an empty proof.
		res.StorageProof = append(res.StorageProof, proof.StorageResult{Key: s.Hex(), Value: (*hexutil.Big)(new(big.Int))})
	}
	return res, nil
}

// TestCaptureProofs writes verified proofs for the fixed accounts at head
// minus 16, and fails when the head, the header or the proofs are missing
// or wrong.
func TestCaptureProofs(t *testing.T) {
	c := newPulseChain(t, 2)
	up := newUpstream(t, c)
	// head - 16 is block 1.
	up.set(func(u *fakeUpstream) { u.head = 17 })
	out := filepath.Join(t.TempDir(), "proofs.json")
	code, stdout, last := runBin(t, "proofs", "-upstream", up.url, "-out", out)
	if want := fmt.Sprintf("captured proofs at block 1 root %x\n", c.blocks[1].Root()); code != 0 || stdout != want {
		t.Fatalf("exit %d, %q, %q; want exit 0, %q", code, stdout, last, want)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var fx ProofFixture
	if err := json.Unmarshal(data, &fx); err != nil {
		t.Fatal(err)
	}
	if fx.Header.Hash() != c.blocks[1].Hash() || len(fx.Entries) != 5 || fx.Entries[2].Address != c.blocks[1].Coinbase() {
		t.Fatalf("fixture header %x with %d entries; want block 1 %x with 5 entries, the third for the coinbase", fx.Header.Hash(), len(fx.Entries), c.blocks[1].Hash())
	}
	for _, e := range fx.Entries {
		if _, err := proof.VerifyAccount(c.blocks[1].Root(), e.Address, e.Result); err != nil {
			t.Fatalf("stored proof for %s: %v", e.Address, err)
		}
	}

	// head - 16 is block 14, which the upstream does not know.
	up.set(func(u *fakeUpstream) { u.head = 30 })
	code, _, last = runBin(t, "proofs", "-upstream", up.url, "-out", out)
	if want := up.errLine(`unknown block "0xe"`); code != 1 || last != want {
		t.Fatalf("unknown header: exit %d, %q; want exit 1, %q", code, last, want)
	}

	up.set(func(u *fakeUpstream) { u.head = 17 })
	up.set(func(u *fakeUpstream) {
		u.tamper = func(n uint64, f map[string]any) { f["stateRoot"] = common.Hash{1}.Hex() }
	})
	code, _, last = runBin(t, "proofs", "-upstream", up.url, "-out", out)
	wpls := common.HexToAddress("0xA1077a294dDE1B09bB078844df40758a5D0f9a27")
	if want := "error: live proof for " + wpls.Hex() + " failed verification: "; code != 1 || !strings.HasPrefix(last, want) {
		t.Fatalf("wrong root: exit %d, %q; want exit 1 and prefix %q", code, last, want)
	}
	up.set(func(u *fakeUpstream) { u.tamper = nil })

	up.set(func(u *fakeUpstream) { u.noProofs[1] = true })
	code, _, last = runBin(t, "proofs", "-upstream", up.url, "-out", out)
	if want := "error: 1/1 upstream requests failed, first: " + strings.TrimPrefix(up.errLine("no proofs at block 1"), "error: "); code != 1 || last != want {
		t.Fatalf("no proofs at block 1: exit %d, %q; want exit 1, %q", code, last, want)
	}

	// An upstream without historical proofs is not used at all.
	up.set(func(u *fakeUpstream) { u.fail["eth_getProof"] = true })
	code, _, last = runBin(t, "proofs", "-upstream", up.url, "-out", out)
	if want := "error: no suitable upstream endpoint"; code != 1 || last != want {
		t.Fatalf("no proofs: exit %d, %q; want exit 1, %q", code, last, want)
	}

	up.set(func(u *fakeUpstream) { u.fail["eth_blockNumber"] = true })
	code, _, last = runBin(t, "proofs", "-upstream", up.url, "-out", out)
	if want := up.errLine("eth_blockNumber unavailable"); code != 1 || last != want {
		t.Fatalf("no head: exit %d, %q; want exit 1, %q", code, last, want)
	}
}

// TestCaptureBlock executes a block with the real executor on proofs from
// the upstream, writes it with its witness, and validates further blocks
// on the warm cache.
func TestCaptureBlock(t *testing.T) {
	c := newPulseChain(t, 4)
	up := newUpstream(t, c)
	out := filepath.Join(t.TempDir(), "block.json")
	code, stdout, last := runBin(t, "block", "-upstream", up.url, "-number", "2", "-count", "2", "-out", out)
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if code != 0 || len(lines) != 3 ||
		!strings.HasPrefix(lines[0], "block 2: 1 txs, gas 21000, rounds ") || !strings.HasSuffix(lines[0], fmt.Sprintf(" -> VALID root %x", c.blocks[2].Root())) ||
		!strings.HasPrefix(lines[1], "warm block 3: 1 txs, gas 21000, rounds ") || !strings.HasSuffix(lines[1], " -> VALID") ||
		!strings.HasPrefix(lines[2], "warm average: ") || !strings.HasSuffix(lines[2], " over 1 blocks") {
		t.Fatalf("exit %d, %q, %q; want block 2 and warm block 3 valid", code, stdout, last)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var fx BlockFixture
	if err := json.Unmarshal(data, &fx); err != nil {
		t.Fatal(err)
	}
	var b types.Block
	if err := rlp.DecodeBytes(fx.Block, &b); err != nil {
		t.Fatal(err)
	}
	if b.Hash() != c.blocks[2].Hash() || fx.Parent.Hash() != c.blocks[1].Hash() || fx.Witness == nil {
		t.Fatalf("fixture block %x parent %x; want %x on %x with a witness", b.Hash(), fx.Parent.Hash(), c.blocks[2].Hash(), c.blocks[1].Hash())
	}

	// Without -number the block four below the head is captured.
	up.set(func(u *fakeUpstream) { u.head = 6 })
	code, stdout, _ = runBin(t, "block", "-upstream", up.url, "-out", out)
	if code != 0 || !strings.HasPrefix(stdout, "block 2: 1 txs") {
		t.Fatalf("default number: exit %d, %q; want block 2", code, stdout)
	}
}

// TestCaptureBlockFailures fails on missing blocks, a wrong transactions
// root, a parent that does not link, a block that does not execute to its
// header, and an unknown next block in the benchmark.
func TestCaptureBlockFailures(t *testing.T) {
	c := newPulseChain(t, 3)
	out := filepath.Join(t.TempDir(), "block.json")
	for _, tc := range []struct {
		name  string
		args  []string
		setup func(u *fakeUpstream)
		want  string // an upstream error message when it has no "error: " prefix
	}{
		{"no head", nil, func(u *fakeUpstream) { u.fail["eth_blockNumber"] = true }, "eth_blockNumber unavailable"},
		{"unknown block", []string{"-number", "9"}, nil, `unknown block "0x9"`},
		{"unknown parent", []string{"-number", "0"}, nil, `unknown block "0xffffffffffffffff"`},
		{"tx root mismatch", []string{"-number", "2"}, func(u *fakeUpstream) {
			u.tamper = func(n uint64, f map[string]any) {
				if n == 2 {
					f["transactions"] = []any{}
				}
			}
		}, "error: tx root mismatch"},
		{"parent mismatch", []string{"-number", "2"}, func(u *fakeUpstream) {
			u.tamper = func(n uint64, f map[string]any) {
				if n == 1 {
					f["extraData"] = "0x01"
				}
			}
		}, "error: parent hash mismatch"},
		{"gas used mismatch", []string{"-number", "2"}, func(u *fakeUpstream) {
			u.tamper = func(n uint64, f map[string]any) {
				if n == 2 {
					f["gasUsed"] = "0x1"
				}
			}
		}, "error: live execution of #2 does not match header: gas used mismatch: remote 1 local 21000"},
		{"warm block missing", []string{"-number", "2", "-count", "2"}, func(u *fakeUpstream) { u.head, u.hide[3] = 4, true }, `unknown block "0x3"`},
	} {
		up := newUpstream(t, c)
		if tc.setup != nil {
			up.set(tc.setup)
		}
		want := tc.want
		if !strings.HasPrefix(want, "error: ") {
			want = up.errLine(want)
		}
		code, _, last := runBin(t, append([]string{"block", "-upstream", up.url, "-out", out}, tc.args...)...)
		if code != 1 || last != want {
			t.Fatalf("%s: exit %d, %q; want exit 1, %q", tc.name, code, last, want)
		}
	}
}

// TestCaptureBlockBadData fails on block data that does not decode, on
// missing state, on an output path that cannot be written, and on a warm
// block that does not execute to its header.
func TestCaptureBlockBadData(t *testing.T) {
	c := newPulseChain(t, 3)
	tamper := func(block uint64, field string, val any) func(u *fakeUpstream) {
		return func(u *fakeUpstream) {
			u.tamper = func(n uint64, f map[string]any) {
				if n == block {
					f[field] = val
				}
			}
		}
	}
	missing := filepath.Join(t.TempDir(), "missing", "block.json")
	for _, tc := range []struct {
		name  string
		args  []string
		setup func(u *fakeUpstream)
		want  string
	}{
		{"bad header", nil, tamper(2, "gasLimit", "zz"), "error: json: "},
		{"bad transactions", nil, tamper(2, "transactions", "zz"), "error: json: "},
		{"no state", nil, func(u *fakeUpstream) { u.noProofs[1] = true }, "error: fetch proofs at #1: "},
		{"output not writable", []string{"-out", missing}, nil, "error: open " + missing + ": no such file or directory"},
		{"warm block mismatch", []string{"-count", "2"}, func(u *fakeUpstream) {
			u.head = 4
			tamper(3, "gasUsed", "0x1")(u)
		}, "error: warm block 3: gas used mismatch: remote 1 local 21000"},
	} {
		up := newUpstream(t, c)
		if tc.setup != nil {
			up.set(tc.setup)
		}
		args := []string{"block", "-upstream", up.url, "-number", "2", "-out", filepath.Join(t.TempDir(), "block.json")}
		code, _, last := runBin(t, append(args, tc.args...)...)
		if code != 1 || !strings.HasPrefix(last, tc.want) {
			t.Fatalf("%s: exit %d, %q; want exit 1 and prefix %q", tc.name, code, last, tc.want)
		}
	}
}

// TestCaptureBlockEmptyWithdrawals keeps an empty withdrawal list when the
// header has a withdrawals root and the upstream leaves the list out.
func TestCaptureBlockEmptyWithdrawals(t *testing.T) {
	up := newUpstream(t, newPulseChain(t, 2))
	up.set(func(u *fakeUpstream) {
		u.tamper = func(n uint64, f map[string]any) {
			if n == 2 {
				f["withdrawalsRoot"] = types.EmptyWithdrawalsHash
			}
		}
	})
	out := filepath.Join(t.TempDir(), "block.json")
	code, _, last := runBin(t, "block", "-upstream", up.url, "-number", "2", "-out", out)
	if code != 0 {
		t.Fatalf("exit %d, %q; want exit 0", code, last)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var fx BlockFixture
	if err := json.Unmarshal(data, &fx); err != nil {
		t.Fatal(err)
	}
	var b types.Block
	if err := rlp.DecodeBytes(fx.Block, &b); err != nil {
		t.Fatal(err)
	}
	if b.Withdrawals() == nil || len(b.Withdrawals()) != 0 {
		t.Fatalf("withdrawals = %v, want an empty list", b.Withdrawals())
	}
}

// TestCaptureBlockWaitsForHead waits until the upstream's head is past the
// next block.
func TestCaptureBlockWaitsForHead(t *testing.T) {
	up := newUpstream(t, newPulseChain(t, 3))
	var once sync.Once
	up.set(func(u *fakeUpstream) {
		u.head = 3
		u.tamper = func(n uint64, f map[string]any) {
			if n == 2 {
				// The head moves after the first check for block 3.
				once.Do(func() {
					time.AfterFunc(time.Second, func() { up.set(func(u *fakeUpstream) { u.head = 4 }) })
				})
			}
		}
	})
	code, stdout, last := runBin(t, "block", "-upstream", up.url, "-number", "2", "-count", "2", "-out", filepath.Join(t.TempDir(), "block.json"))
	if code != 0 || !strings.Contains(stdout, "warm block 3: 1 txs") {
		t.Fatalf("exit %d, %q, %q; want warm block 3", code, stdout, last)
	}
}
