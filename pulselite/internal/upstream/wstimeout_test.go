package upstream

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/rpc"
)

type slowService struct{ release chan struct{} }

func (s *slowService) Wait() error {
	<-s.release
	return nil
}

// A websocket call that runs out of its endpoint timeout returns the bare
// context error, not a url.Error. It must still become a short timeout error
// without the key.
func TestWebsocketTimeoutHidesKey(t *testing.T) {
	svc := &slowService{release: make(chan struct{})}
	srv := rpc.NewServer()
	if err := srv.RegisterName("slow", svc); err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv.WebsocketHandler([]string{"*"}))
	defer hs.Close()
	defer srv.Stop()
	defer close(svc.release)

	url := "ws" + strings.TrimPrefix(hs.URL, "http") + "/" + testKey
	p, err := NewPool([]string{url})
	if err != nil {
		t.Fatal(err)
	}
	// The endpoint's own timeout runs out; the caller's context does not.
	p.Timeout = 200 * time.Millisecond
	err = p.Call(context.Background(), nil, false, "slow_wait")
	var te *TransportError
	if !errors.As(err, &te) || te.Reason != "timeout" {
		t.Fatalf("err = %v, want a timeout TransportError", err)
	}
	assertNoKey(t, "websocket timeout", err)
}
