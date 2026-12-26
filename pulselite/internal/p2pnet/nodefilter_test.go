package p2pnet

import (
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/p2p/enode"
)

// batches is a source like a discovery lookup: after Close it still returns the
// rest of the current batch.
type batches struct {
	mu     sync.Mutex
	nd     *enode.Node
	left   int
	closed bool
}

func (b *batches) Next() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.left == 0 {
		if b.closed {
			return false
		}
		b.left = 16
	}
	b.left--
	return true
}
func (b *batches) Node() *enode.Node { return b.nd }
func (b *batches) Close()            { b.mu.Lock(); b.closed = true; b.mu.Unlock() }

func TestNodeFilterClose(t *testing.T) {
	nd := testEnode(t, 30303)
	for i := 0; i < 300; i++ {
		f := newNodeFilter(&batches{nd: nd}, func(n *enode.Node) *enode.Node {
			time.Sleep(time.Duration(rand.Intn(300)) * time.Microsecond)
			if rand.Intn(4) == 0 {
				return n
			}
			return nil
		}, 16)
		read := make(chan struct{})
		go func() {
			defer close(read)
			for f.Next() {
				if f.Node() == nil {
					t.Error("nil node")
				}
			}
		}()
		time.Sleep(time.Duration(rand.Intn(1000)) * time.Microsecond)
		done := make(chan struct{})
		go func() { f.Close(); f.Close(); <-read; close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("round %d: Close did not return", i)
		}
	}
}

// The end of the source ends the filter after the running checks.
func TestNodeFilterEnd(t *testing.T) {
	var nodes []*enode.Node
	for i := 0; i < 40; i++ {
		nodes = append(nodes, testEnode(t, 30303+i))
	}
	f := newNodeFilter(enode.IterNodes(nodes), func(n *enode.Node) *enode.Node {
		if n.TCP()%2 == 0 {
			return nil
		}
		return n
	}, 4)
	got := 0
	for f.Next() {
		got++
	}
	if got != 20 {
		t.Fatalf("%d nodes, want 20", got)
	}
	f.Close()
}
