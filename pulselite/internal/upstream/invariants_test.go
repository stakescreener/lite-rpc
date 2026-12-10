package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/rpc"
)

// What endpoint e does with element i: answer, answer with an element
// error, or answer with a value that fails the check.
const (
	planOK = iota
	planElemErr
	planBadValue
)

// planSvc answers test_get(i) with i*100+ep, or an error, as the plan says,
// and records which elements it was sent.
type planSvc struct {
	ep   int
	plan func(ep, i int) int
	mu   *sync.Mutex
	sent map[[2]int]int
}

func (s *planSvc) Get(i int) (int, error) {
	s.mu.Lock()
	s.sent[[2]int{s.ep, i}]++
	s.mu.Unlock()
	if s.plan(s.ep, i) == planElemErr {
		return 0, errors.New("missing trie node")
	}
	return i*100 + s.ep, nil
}

// FuzzBatchInvariants: under any mix of element errors, failed checks and
// unreachable endpoints, Batch and BatchChecked end, never send an element
// to the same endpoint twice, and fail an element only if every endpoint
// failed it.
func FuzzBatchInvariants(f *testing.F) {
	f.Add([]byte{0}, uint8(1), uint8(5), uint8(2), uint8(0), false)
	f.Add([]byte{1, 0, 2, 0, 1}, uint8(3), uint8(40), uint8(4), uint8(0), true)
	f.Add([]byte{1, 1, 1}, uint8(2), uint8(9), uint8(20), uint8(1), true)
	f.Add([]byte{2, 2, 0}, uint8(4), uint8(33), uint8(1), uint8(5), true)
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7}, uint8(5), uint8(64), uint8(3), uint8(30), false)
	f.Fuzz(func(t *testing.T, planBytes []byte, nEps, nElems, batchSize, down uint8, checked bool) {
		if len(planBytes) == 0 {
			return
		}
		eps, n := 1+int(nEps)%5, 1+int(nElems)%64
		plan := func(ep, i int) int { return int(planBytes[(ep*31+i)%len(planBytes)]) % 3 }
		mu, sent := new(sync.Mutex), map[[2]int]int{}
		clients := map[string]*rpc.Client{}
		live := make([]bool, eps)
		for e := 0; e < eps; e++ {
			srv := rpc.NewServer()
			if err := srv.RegisterName("test", &planSvc{ep: e, plan: plan, mu: mu, sent: sent}); err != nil {
				t.Fatal(err)
			}
			c := rpc.DialInProc(srv)
			if live[e] = down&(1<<e) == 0; !live[e] {
				c.Close() // unreachable: every batch it gets fails
			}
			clients[fmt.Sprintf("ep%d", e)] = c
			defer srv.Stop()
		}
		p := NewPoolFromClients(clients)
		p.BatchSize, p.Parallel = 1+int(batchSize)%8, 4
		res := make([]int, n)
		elems := make([]rpc.BatchElem, n)
		for i := range elems {
			elems[i] = rpc.BatchElem{Method: "test_get", Args: []any{i}, Result: &res[i]}
		}
		var check func(i int) error
		if checked {
			check = func(i int) error {
				if plan(res[i]%100, i) == planBadValue {
					return errors.New("proof rejected")
				}
				return nil
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		start := time.Now()
		err := p.BatchChecked(ctx, false, elems, check)
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("batch of %d took %v", n, took)
		}
		for k, c := range sent {
			if c > 1 {
				t.Fatalf("endpoint %d got element %d %d times", k[0], k[1], c)
			}
		}
		failed := 0
		for i := range elems {
			canSucceed := false
			for e := 0; e < eps; e++ {
				pl := plan(e, i)
				canSucceed = canSucceed || live[e] && (pl == planOK || pl == planBadValue && !checked)
			}
			switch {
			case elems[i].Error != nil:
				failed++
				if canSucceed {
					t.Fatalf("element %d failed (%v), but an endpoint answers it", i, elems[i].Error)
				}
			case !canSucceed:
				t.Fatalf("element %d answered (%d), but no endpoint answers it", i, res[i])
			case res[i]/100 != i || !live[res[i]%100] || checked && plan(res[i]%100, i) != planOK:
				t.Fatalf("element %d has a wrong answer %d", i, res[i])
			}
		}
		if (err == nil) != (failed == 0) {
			t.Fatalf("batch err %v with %d failed elements", err, failed)
		}
	})
}

// FuzzProxyHealth: with any sequence of upstream replies, three failures in
// a row (5xx, 429, 408, a dropped connection, a timeout, or a body that is
// not JSON) always bench the endpoint, and a 200 with JSON never does.
// Other 4xx statuses are left out: their handling is under review.
func FuzzProxyHealth(f *testing.F) {
	f.Add([]byte{0, 1, 1, 1, 0})
	f.Add([]byte{5, 6, 7, 0, 2, 3, 4})
	f.Add([]byte{0, 0, 1, 0, 1, 1, 0})
	f.Add([]byte{0, 0, 0, 0})
	const answer = `{"jsonrpc":"2.0","id":1,"result":"0x1"}`
	var mu sync.Mutex
	var kind byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		mu.Lock()
		k := kind
		mu.Unlock()
		switch k {
		case 0:
			io.WriteString(w, answer)
		case 1:
			w.WriteHeader(http.StatusInternalServerError)
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 3:
			w.WriteHeader(http.StatusTooManyRequests)
		case 4:
			w.WriteHeader(http.StatusRequestTimeout)
		case 5: // drop the connection
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
		case 6: // answer after the timeout
			time.Sleep(150 * time.Millisecond)
			io.WriteString(w, answer)
		case 7:
			io.WriteString(w, "<html>bad gateway</html>")
		}
	}))
	defer srv.Close()
	f.Fuzz(func(t *testing.T, replies []byte) {
		p, err := NewPool([]string{srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		p.Timeout = 50 * time.Millisecond
		e := p.Endpoints()[0]
		inARow := 0
		for _, r := range replies[:min(len(replies), 12)] {
			mu.Lock()
			kind = r % 8
			mu.Unlock()
			before := e.healthy()
			out, err := p.Proxy(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId"}`))
			if r%8 == 0 {
				inARow = 0
				if err != nil || string(out) != answer {
					t.Fatalf("200 answer: %s, %v", out, err)
				}
				if before && !e.healthy() {
					t.Fatal("a 200 answer benched the endpoint")
				}
				continue
			}
			inARow++
			if err == nil {
				t.Fatalf("reply kind %d accepted: %s", r%8, out)
			}
			if inARow >= 3 && e.healthy() {
				t.Fatalf("%d failures in a row (last kind %d) did not bench the endpoint", inARow, r%8)
			}
		}
	})
}
