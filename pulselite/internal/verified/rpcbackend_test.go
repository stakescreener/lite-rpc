package verified_test

import (
	"context"
	"math/big"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/pulsechainlite/pulselite/internal/chain"
	"github.com/pulsechainlite/pulselite/internal/exec"
	"github.com/pulsechainlite/pulselite/internal/proof"
	"github.com/pulsechainlite/pulselite/internal/testutil"
	"github.com/pulsechainlite/pulselite/internal/upstream"
	"github.com/pulsechainlite/pulselite/internal/verified"
)

// upstreamAPI serves eth_getProof and eth_getCode from a test chain like an
// archive node. A lying upstream corrupts the balance in every proof, or the
// code it returns.
type upstreamAPI struct {
	c        *testutil.Chain
	be       *testutil.Backend
	badCode  bool
	proofs   atomic.Int32
	codeReqs atomic.Int32
}

func (a *upstreamAPI) at(block rpc.BlockNumberOrHash) verified.BlockRef {
	h := a.c.Genesis.Header()
	if hash, ok := block.Hash(); ok {
		if hh := a.c.Header(hash); hh != nil {
			h = hh
		}
	} else if n, _ := block.Number(); n > 0 {
		h = a.c.Blocks[n-1].Header()
	}
	return verified.BlockRef{Hash: h.Hash(), Number: h.Number.Uint64()}
}

func (a *upstreamAPI) GetProof(ctx context.Context, addr common.Address, slots []common.Hash, block rpc.BlockNumberOrHash) (*proof.AccountResult, error) {
	a.proofs.Add(1)
	res, err := a.be.Proofs(ctx, a.at(block), []verified.ProofRequest{{Address: addr, Slots: slots}})
	if err != nil {
		return nil, err
	}
	return res[0], nil
}

func (a *upstreamAPI) GetCode(ctx context.Context, addr common.Address, block rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	a.codeReqs.Add(1)
	codes, err := a.be.Codes(ctx, a.at(block), []verified.CodeRequest{{Address: addr}})
	if err != nil {
		return nil, err
	}
	if a.badCode {
		return append(common.CopyBytes(codes[0]), 0x00), nil
	}
	return codes[0], nil
}

// newPool returns a pool over one lying and one honest upstream. The pool
// rotates its first choice on every request, so consecutive requests start
// with the liar and with the honest upstream in turn.
func newPool(t *testing.T, liar, honest *upstreamAPI) *upstream.Pool {
	t.Helper()
	clients := map[string]*rpc.Client{}
	for name, api := range map[string]*upstreamAPI{"liar": liar, "honest": honest} {
		srv := rpc.NewServer()
		if err := srv.RegisterName("eth", api); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(srv.Stop)
		clients[name] = rpc.DialInProc(srv)
	}
	return upstream.NewPoolFromClients(clients)
}

// TestRPCBackendRetriesRejectedProof reads a balance through a pool with one
// upstream that lies in every proof. Each read must fall back to the honest
// upstream, and the liar must be benched instead of being asked again.
func TestRPCBackendRetriesRejectedProof(t *testing.T) {
	tc := testutil.NewChain(2)
	head := tc.Blocks[len(tc.Blocks)-1].Header()
	liar := &upstreamAPI{c: tc, be: &testutil.Backend{C: tc, Corrupt: true}}
	honest := &upstreamAPI{c: tc, be: &testutil.Backend{C: tc}}
	pool := newPool(t, liar, honest)
	want := tc.Balance(head.Root, tc.Sender).ToBig()

	const reads = 8
	failed := 0
	var firstErr error
	for i := 0; i < reads; i++ {
		// A fresh cache per read, so every read fetches a proof.
		ch, err := chain.Open("", tc.Config, chain.Windows{Headers: 8192, Logs: 1024, Reorg: 128})
		if err != nil {
			t.Fatal(err)
		}
		ch.AddHeader(head)
		src := verified.NewSource(memorydb.New(), &verified.RPCBackend{Pool: pool}, ch)
		ex := exec.New(tc.Config, src, ch, 40)
		var got *big.Int
		err = ex.ReadState(context.Background(), head, func(sdb *state.StateDB) error {
			got = sdb.GetBalance(tc.Sender).ToBig()
			return nil
		})
		if err != nil {
			failed++
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if got.Cmp(want) != 0 {
			t.Fatalf("read %d: balance %s, want %s", i, got, want)
		}
	}
	if failed > 0 {
		t.Fatalf("%d of %d reads failed with an honest upstream in the pool, first: %v", failed, reads, firstErr)
	}
	// Three rejected proofs in a row bench an endpoint.
	if n := liar.proofs.Load(); n > 3 {
		t.Fatalf("lying upstream served %d of %d proof requests, want it benched after 3", n, reads)
	}
}

// TestRPCBackendRetriesRejectedCode fetches code through a pool with one
// upstream that returns wrong code. Two requests in a row start once with
// each upstream; both must return the right code.
func TestRPCBackendRetriesRejectedCode(t *testing.T) {
	tc := testutil.NewChain(2)
	head := tc.Blocks[len(tc.Blocks)-1].Header()
	liar := &upstreamAPI{c: tc, be: &testutil.Backend{C: tc}, badCode: true}
	honest := &upstreamAPI{c: tc, be: &testutil.Backend{C: tc}}
	be := &verified.RPCBackend{Pool: newPool(t, liar, honest)}
	at := verified.BlockRef{Hash: head.Hash(), Number: head.Number.Uint64()}
	hash := crypto.Keccak256Hash(testutil.StoreCode)
	for i := 0; i < 2; i++ {
		codes, err := be.Codes(context.Background(), at, []verified.CodeRequest{{Address: tc.Store, Hash: hash}})
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		if err := proof.VerifyCode(hash, codes[0]); err != nil {
			t.Fatalf("request %d returned the lying upstream's code: %v", i, err)
		}
	}
	if liar.codeReqs.Load() == 0 {
		t.Fatal("the lying upstream was never asked; the test does not cover it")
	}
}

// TestRPCBackendRetriesRejectedCodeInLargeBatch fetches one code more than
// fits in a batch through a pool with one upstream that returns wrong code.
// The pool sends the two batches to different upstreams, so some codes come
// first from the liar. Each of those must be asked again from the honest
// upstream, not from the liar a second time.
func TestRPCBackendRetriesRejectedCodeInLargeBatch(t *testing.T) {
	tc := testutil.NewChain(2)
	head := tc.Blocks[len(tc.Blocks)-1].Header()
	liar := &upstreamAPI{c: tc, be: &testutil.Backend{C: tc}, badCode: true}
	honest := &upstreamAPI{c: tc, be: &testutil.Backend{C: tc}}
	be := &verified.RPCBackend{Pool: newPool(t, liar, honest)}
	at := verified.BlockRef{Hash: head.Hash(), Number: head.Number.Uint64()}
	hash := crypto.Keccak256Hash(testutil.StoreCode)
	reqs := make([]verified.CodeRequest, be.Pool.BatchSize+1)
	for i := range reqs {
		reqs[i] = verified.CodeRequest{Address: tc.Store, Hash: hash}
	}
	// The first choice of upstream rotates, so over four requests each
	// upstream gets the full batch and the one-code batch.
	for i := 0; i < 4; i++ {
		codes, err := be.Codes(context.Background(), at, reqs)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		for j, code := range codes {
			if err := proof.VerifyCode(hash, code); err != nil {
				t.Fatalf("request %d, code %d returned the lying upstream's code: %v", i, j, err)
			}
		}
	}
	if liar.codeReqs.Load() == 0 {
		t.Fatal("the lying upstream was never asked; the test does not cover it")
	}
}
