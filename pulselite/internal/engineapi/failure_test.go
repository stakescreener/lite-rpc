package engineapi

import (
	"context"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/beacon/engine"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/pulsechainlite/pulselite/internal/config"
	"github.com/pulsechainlite/pulselite/internal/exec"
	"github.com/pulsechainlite/pulselite/internal/testutil"
)

func TestNewPayloadV1WithoutWithdrawals(t *testing.T) {
	tc := testutil.NewChain(1)
	api, ch := newAPI(t, tc, config.ModeRPC)
	h := tc.Blocks[0].Header()
	h.WithdrawalsHash = nil
	b := types.NewBlockWithHeader(h).WithBody(types.Body{Transactions: tc.Blocks[0].Transactions()})
	st, err := api.NewPayloadV1(payload(b))
	if err != nil || st.Status != engine.SYNCING {
		t.Fatalf("status %s, err %v, want SYNCING", st.Status, err)
	}
	if ch.Block(b.Hash()) == nil {
		t.Fatal("block not stored")
	}
}

// A bad proof says nothing about the block, so it is not a mismatch.
func TestValidateWithoutState(t *testing.T) {
	tc := testutil.NewChain(1)
	api, ch := newAPIWith(t, tc, config.ModeFull, &testutil.Backend{C: tc, Corrupt: true}, Hooks{})
	b := tc.Blocks[0]
	err := api.validate(context.Background(), b)
	var inv *exec.InvalidBlockError
	if err == nil || errors.As(err, &inv) {
		t.Fatalf("err = %v, want an error that does not call the block invalid", err)
	}
	if ch.IsValid(b.Hash()) {
		t.Fatal("block marked valid")
	}
}

// Failing to store the receipts does not make a valid block invalid.
func TestValidateReceiptsNotStored(t *testing.T) {
	tc := testutil.NewChain(1)
	api, ch := newAPI(t, tc, config.ModeFull)
	if err := ch.Close(); err != nil {
		t.Fatal(err)
	}
	b := tc.Blocks[0]
	if err := api.validate(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	if !ch.IsValid(b.Hash()) || ch.HasReceipts(b.Hash()) {
		t.Fatalf("valid %v, receipts %v; want a valid block without receipts", ch.IsValid(b.Hash()), ch.HasReceipts(b.Hash()))
	}
}

func TestGetPayloadV1Unknown(t *testing.T) {
	tc := testutil.NewChain(1)
	api, _ := newAPI(t, tc, config.ModeValidator)
	if _, err := api.GetPayloadV1(engine.PayloadID{byte(engine.PayloadV1), 9}); err != engine.UnknownPayload {
		t.Fatalf("err = %v, want %v", err, engine.UnknownPayload)
	}
}

func TestGetPayloadStillBuilding(t *testing.T) {
	t.Parallel() // waits out the eight-second limit
	tc := testutil.NewChain(1)
	api, _ := newAPI(t, tc, config.ModeValidator)
	id := engine.PayloadID{byte(engine.PayloadV2), 1}
	api.mu.Lock()
	api.payloads[id] = &buildJob{done: make(chan struct{})}
	api.mu.Unlock()
	_, err := api.GetPayloadV2(id)
	wantEngineErr(t, err, engine.GenericServerError, "payload still building")
}

// A block below the window is null and keeps its place in the range.
func TestPayloadBodiesBelowWindow(t *testing.T) {
	tc := testutil.NewChain(3)
	api, ch := newAPI(t, tc, config.ModeRPC)
	ch.AddBlock(tc.Blocks[1])
	ch.AddBlock(tc.Blocks[2])
	if _, err := ch.SetHead(tc.Blocks[2].Hash()); err != nil {
		t.Fatal(err)
	}
	bodies, err := api.GetPayloadBodiesByRangeV1(1, 3)
	if err != nil || len(bodies) != 3 || bodies[0] != nil || bodies[1] == nil || bodies[2] == nil {
		t.Fatalf("bodies = %v, %v; want null, then blocks 2 and 3", bodies, err)
	}
}
