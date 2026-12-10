package p2pnet

import (
	"bytes"
	"runtime"
	"runtime/metrics"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/rlp"
)

const mib = 1 << 20

// maxReply is the eth and snap protocols' message size limit (go-ethereum's
// maxMessageSize). rlpx itself carries up to 16 MiB.
const maxReply = 10 * mib

// peakHeap runs fn and returns the peak growth of the live heap meanwhile
// (sampled every millisecond) and the time it took.
func peakHeap(fn func()) (uint64, time.Duration) {
	runtime.GC()
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(sample)
	base, peak := sample[0].Value.Uint64(), uint64(0)
	done, sampled := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			metrics.Read(sample)
			if v := sample[0].Value.Uint64(); v > base && v-base > peak {
				peak = v - base
			}
			select {
			case <-done:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	start := time.Now()
	fn()
	took := time.Since(start)
	close(done)
	<-sampled
	return peak, took
}

// listOf returns the RLP list [id, [item, item, ...], tail...] with n
// items, with the list headers written by hand.
func listOf(id uint64, item []byte, n int, tail ...byte) []byte {
	idEnc, _ := rlp.EncodeToBytes(id)
	inner := bytes.Repeat(item, n)
	body := append(append(idEnc, listHeader(len(inner))...), inner...)
	body = append(body, tail...)
	return append(listHeader(len(body)), body...)
}

func listHeader(size int) []byte {
	if size < 56 {
		return []byte{0xc0 + byte(size)}
	}
	var be []byte
	for s := size; s > 0; s >>= 8 {
		be = append([]byte{byte(s)}, be...)
	}
	return append([]byte{0xf7 + byte(len(be))}, be...)
}

func TestBombDeclaredLength(t *testing.T) {
	// A list that says it holds 2^40 bytes, in a 9-byte message.
	payload := []byte{0xfc, 0x01, 0x00, 0x00, 0x00, 0x00, 0x01, 0x02, 0x03}
	for _, k := range replyKinds {
		var err error
		peak, took := peakHeap(func() { _, _, err = handleReply(k, payload) })
		if err == nil || peak > mib || took > 100*time.Millisecond {
			t.Fatalf("code %d: %v, %d KiB peak in %v; want an error, under 1 MiB", k.code, err, peak>>10, took)
		}
	}
}

func TestBombTinyItems(t *testing.T) {
	for _, c := range []struct {
		name string
		kind replyKind
		item []byte
		tail []byte
	}{
		{"ByteCodes of empty codes", replyKinds[6], []byte{0x80}, nil},
		{"TrieNodes of empty nodes", replyKinds[7], []byte{0x80}, nil},
		{"StorageRanges of empty slot lists", replyKinds[5], []byte{0xc0}, []byte{0xc0}},
		{"BlockBodies of empty bodies", replyKinds[1], []byte{0xc2, 0xc0, 0xc0}, nil},
		{"Receipts of empty lists", replyKinds[2], []byte{0xc0}, nil},
	} {
		for _, size := range []int{maxReply - 64, 16*mib - 64} {
			n := size / len(c.item)
			payload := listOf(7, c.item, n, c.tail...)
			var err error
			var delivered bool
			peak, took := peakHeap(func() { _, delivered, err = handleReply(c.kind, payload) })
			t.Logf("%s, %d items in %d KiB: delivered %v, err %v, %d MiB peak, %v", c.name, n, len(payload)>>10, delivered, err, peak/mib, took)
			if size > maxReply {
				if err == nil {
					t.Errorf("%s: %d KiB reply above the %d MiB protocol limit accepted", c.name, len(payload)>>10, maxReply/mib)
				}
				continue
			}
			// go-ethereum's decoder holds about 60 bytes per one-byte item
			// (a slice header and its bookkeeping): this bound guards that
			// rate, it does not make it small.
			if !delivered || peak > 96*maxReply || took > slow*5*time.Second {
				t.Errorf("%s: delivered %v (%v), %d MiB peak in %v; want delivered, at most %d MiB and 5 s", c.name, delivered, err, peak/mib, took, 96*maxReply/mib)
			}
		}
	}
}
