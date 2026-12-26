package p2pnet

import (
	"context"
	"sync"

	"github.com/ethereum/go-ethereum/p2p/enode"
)

// nodeFilter checks the nodes of an iterator in parallel. It replaces
// enode.AsyncFilter, whose Close can wait forever: Close collects every worker
// slot while the reading goroutine may still wait for one. That kept the whole
// node from stopping until Docker killed it.
type nodeFilter struct {
	src    enode.Iterator
	out    chan *enode.Node
	cur    *enode.Node
	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once
}

// newNodeFilter returns the nodes of src for which check returns a node. check
// runs on workers goroutines.
func newNodeFilter(src enode.Iterator, check func(*enode.Node) *enode.Node, workers int) enode.Iterator {
	f := &nodeFilter{src: src, out: make(chan *enode.Node)}
	f.ctx, f.cancel = context.WithCancel(context.Background())
	work := make(chan *enode.Node)
	go func() {
		defer close(work)
		for f.ctx.Err() == nil && src.Next() {
			select {
			case work <- src.Node():
			case <-f.ctx.Done():
			}
		}
	}()
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for nd := range work {
				if f.ctx.Err() != nil {
					continue
				}
				if nn := check(nd); nn != nil {
					select {
					case f.out <- nn:
					case <-f.ctx.Done():
					}
				}
			}
		}()
	}
	go func() {
		wg.Wait()
		close(f.out)
	}()
	return f
}

// Next waits for the next node that passes; false when the iterator has ended.
func (f *nodeFilter) Next() bool {
	f.cur = <-f.out
	return f.cur != nil
}

// Node returns the current node.
func (f *nodeFilter) Node() *enode.Node { return f.cur }

// Close ends the iterator and waits for running checks.
func (f *nodeFilter) Close() {
	f.once.Do(func() {
		f.cancel()
		f.src.Close()
		for range f.out {
		}
	})
}
