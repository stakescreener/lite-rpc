package engineapi

import (
	"context"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/beacon/engine"
	"github.com/pulsechainlite/pulselite/internal/config"
	"github.com/pulsechainlite/pulselite/internal/proof"
	"github.com/pulsechainlite/pulselite/internal/testutil"
	"github.com/pulsechainlite/pulselite/internal/verified"
)

// heldBackend holds every proof request until release is closed.
type heldBackend struct {
	*testutil.Backend
	release chan struct{}
}

func (b *heldBackend) Proofs(ctx context.Context, at verified.BlockRef, reqs []verified.ProofRequest) ([]*proof.AccountResult, error) {
	select {
	case <-b.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return b.Backend.Proofs(ctx, at, reqs)
}

// forkchoiceUpdated waits a short while for a validation that is still
// running, then answers SYNCING instead of blocking the consensus client.
func TestForkchoiceStopsWaitingForSlowValidation(t *testing.T) {
	tc := testutil.NewChain(1)
	be := &heldBackend{Backend: &testutil.Backend{C: tc}, release: make(chan struct{})}
	api, ch := newAPIWith(t, tc, config.ModeFull, be, Hooks{})
	api.deadline = time.Nanosecond
	b := tc.Blocks[0]
	if st, _ := api.NewPayloadV2(payload(b)); st.Status != engine.SYNCING {
		t.Fatalf("newPayload = %s, want SYNCING while the state is held", st.Status)
	}
	start := time.Now()
	resp, err := api.ForkchoiceUpdatedV2(fcu(b.Hash(), b.Hash(), tc.Genesis.Hash()), nil)
	if err != nil || resp.PayloadStatus.Status != engine.SYNCING {
		t.Fatalf("forkchoiceUpdated = %s, %v; want SYNCING", resp.PayloadStatus.Status, err)
	}
	if el := time.Since(start); el < time.Second {
		t.Fatalf("forkchoiceUpdated answered after %s without waiting for the validation", el)
	}
	close(be.release)
	deadline := time.Now().Add(20 * time.Second)
	for !ch.IsValid(b.Hash()) {
		if time.Now().After(deadline) {
			t.Fatal("validation did not finish after the state was released")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
