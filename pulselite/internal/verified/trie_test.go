package verified

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
)

func TestParseMissingNode(t *testing.T) {
	hash, owner := common.Hash{0xaa}, common.Hash{0xbb}
	typed := &trie.MissingNodeError{NodeHash: hash, Path: []byte{1, 2}}
	if got, ok := ParseMissingNode(fmt.Errorf("read: %w", typed)); !ok || got != typed {
		t.Fatalf("wrapped error = %v, %v", got, ok)
	}
	// StateDB flattens some errors with %v: the text is parsed instead.
	flat := fmt.Errorf("commit: %v", &trie.MissingNodeError{NodeHash: hash, Owner: owner, Path: []byte{3}})
	got, ok := ParseMissingNode(flat)
	if !ok || got.NodeHash != hash || got.Owner != owner || !bytes.Equal(got.Path, []byte{3}) {
		t.Fatalf("flattened error = %+v, %v", got, ok)
	}
	got, ok = ParseMissingNode(fmt.Errorf("commit: %v", &trie.MissingNodeError{NodeHash: hash, Path: []byte{}}))
	if !ok || got.Owner != (common.Hash{}) || len(got.Path) != 0 {
		t.Fatalf("account trie error = %+v, %v", got, ok)
	}
	for _, err := range []error{
		nil,
		errors.New("disk full"),
		fmt.Errorf("missing trie node %x (path abc)", hash), // odd number of path digits
	} {
		if got, ok := ParseMissingNode(err); ok || got != nil {
			t.Errorf("ParseMissingNode(%v) = %v, %v", err, got, ok)
		}
	}
}

func TestMissesSummary(t *testing.T) {
	m := newMisses()
	if !m.Empty() || m.Count() != 0 || m.String() != "" {
		t.Fatal("new misses not empty")
	}
	a, slot, code, hdr := common.HexToAddress("0x1"), common.Hash{2}, common.Hash{3}, common.Hash{4}
	m.addAccount(a, nil)
	m.addSlot(a, slot, nil)
	m.addCode(a, code)
	m.AddHeader(hdr, 5)
	m.addSibling(common.Hash{6}, []byte{7}, common.Hash{8})
	want := fmt.Sprintf("account %s; slot %s/%s; code %s (%x); header #5 %x; sibling owner=%x path=07",
		a.Hex(), a.Hex(), slot.Hex(), a.Hex(), code, hdr, common.Hash{6})
	if got := m.String(); got != want {
		t.Fatalf("String = %s\nwant     %s", got, want)
	}
	if m.Empty() || m.Count() != 5 {
		t.Fatalf("Count = %d, want 5", m.Count())
	}

	// A known stopping node is kept when the same key misses again without one.
	at := &sibling{path: []byte{1}, hash: common.Hash{9}}
	m.addAccount(a, at)
	m.addAccount(a, nil)
	m.addSlot(a, slot, at)
	m.addSlot(a, slot, nil)
	if m.accounts[a] != at || m.slots[a][slot] != at || m.Count() != 5 {
		t.Fatal("stopping node replaced by a later miss without one")
	}

	many := newMisses()
	for i := 0; i < 10; i++ {
		many.addAccount(common.BigToAddress(big.NewInt(int64(i+1))), nil)
	}
	s := many.String()
	if parts := strings.Split(s, "; "); len(parts) != 9 || parts[8] != "... 2 more" {
		t.Fatalf("String = %s, want 8 items and a count of the rest", s)
	}
}

func TestNodeOf(t *testing.T) {
	mn := &trie.MissingNodeError{NodeHash: common.Hash{1}, Owner: common.Hash{2}, Path: []byte{3, 4}}
	got := nodeOf(fmt.Errorf("get: %w", mn))
	if got == nil || got.hash != mn.NodeHash || got.owner != mn.Owner || !bytes.Equal(got.path, mn.Path) {
		t.Fatalf("nodeOf = %+v", got)
	}
	if nodeOf(errors.New("other")) != nil {
		t.Fatal("node for an unrelated error")
	}
}

func TestCompactEncoding(t *testing.T) {
	for _, c := range []struct {
		nibbles []byte
		leaf    bool
	}{
		{nil, false}, {nil, true}, {[]byte{1}, false}, {[]byte{1}, true}, {[]byte{1, 2, 3, 4}, false}, {[]byte{0xf, 0, 0xa}, true},
	} {
		enc := hexToCompact(c.nibbles, c.leaf)
		got, leaf := compactToHex(enc)
		if !bytes.Equal(got, c.nibbles) || leaf != c.leaf {
			t.Errorf("%x leaf=%v: round trip %x leaf=%v", c.nibbles, c.leaf, got, leaf)
		}
	}
	if got, leaf := compactToHex(nil); got != nil || leaf {
		t.Fatalf("empty key = %x, %v", got, leaf)
	}
}

func TestDecodeNode(t *testing.T) {
	short, _ := rlp.EncodeToBytes([]any{hexToCompact([]byte{1, 2}, true), []byte("v")})
	n, err := decodeNode(short)
	if err != nil || !n.short || !n.leaf || !bytes.Equal(n.key, []byte{1, 2}) {
		t.Fatalf("short node = %+v, %v", n, err)
	}
	kids := make([]any, 17)
	for i := range kids {
		kids[i] = []byte{}
	}
	kids[3] = bytes.Repeat([]byte{0xab}, 32)
	full, _ := rlp.EncodeToBytes(kids)
	n, err = decodeNode(full)
	if err != nil || n.short || len(n.kids[3]) != 33 {
		t.Fatalf("full node = %+v, %v", n, err)
	}

	three, _ := rlp.EncodeToBytes([]any{[]byte{1}, []byte{2}, []byte{3}})
	listKey, _ := rlp.EncodeToBytes([]any{[]any{[]byte{1}}, []byte{2}})
	for _, c := range []struct {
		name string
		blob []byte
		want string
	}{
		{"not a list", []byte{0x05}, "rlp: expected List"},
		{"three items", three, "invalid node with 3 items"},
		{"key is a list", listKey, "rlp: expected String or Byte"},
		{"truncated item", []byte{0xc2, 0x83, 0x01}, "rlp: value size exceeds available input length"},
	} {
		if _, err := decodeNode(c.blob); err == nil || err.Error() != c.want {
			t.Errorf("%s: err = %v, want %s", c.name, err, c.want)
		}
	}
}

func TestChildRef(t *testing.T) {
	node := []byte{0xc2, 0x01, 0x02}
	h := crypto.Keccak256Hash(node)
	nodes := map[common.Hash][]byte{h: node}
	ref, _ := rlp.EncodeToBytes(h)
	if got, ok := childRef(ref, nodes); !ok || !bytes.Equal(got, node) {
		t.Fatalf("hash reference = %x, %v", got, ok)
	}
	missing, _ := rlp.EncodeToBytes(common.Hash{1})
	if _, ok := childRef(missing, nodes); ok {
		t.Fatal("reference to a node outside the proof resolved")
	}
	if got, ok := childRef(node, nodes); !ok || !bytes.Equal(got, node) {
		t.Fatalf("embedded node = %x, %v", got, ok)
	}
	if _, ok := childRef([]byte{0x82, 0x01, 0x02}, nodes); ok {
		t.Fatal("short string resolved")
	}
	if _, ok := childRef([]byte{0xb8}, nodes); ok {
		t.Fatal("malformed reference resolved")
	}
}

func TestReconstructSiblingNeedsProof(t *testing.T) {
	if _, err := reconstructSibling(common.Hash{1}, nil, nil, []byte{1}, common.Hash{2}); err != errNoSibling {
		t.Fatalf("err = %v, want %v", err, errNoSibling)
	}
	root := []byte{0x05}
	nodes := map[common.Hash][]byte{crypto.Keccak256Hash(root): root}
	if _, err := reconstructSibling(crypto.Keccak256Hash(root), nodes, nil, []byte{1}, common.Hash{2}); err == nil || err.Error() != "rlp: expected List" {
		t.Fatalf("err = %v, want a decode error", err)
	}
}

func TestResolveFromPostStateNeedsPostState(t *testing.T) {
	s := NewSource(memorydb.New(), nil, nil)
	r := s.newReader(common.Hash{})
	if s.resolveFromPostState(context.Background(), nil, r, sibling{path: []byte{1}}, common.Hash{}) {
		t.Fatal("resolved without a post-state")
	}
	if s.resolveFromPostState(context.Background(), &PostState{}, r, sibling{}, common.Hash{}) {
		t.Fatal("resolved the root itself")
	}
	if _, err := s.postAccount(common.Hash{1}, common.Address{}, map[common.Hash][]byte{}); err != errNoSibling {
		t.Fatalf("postAccount err = %v, want %v", err, errNoSibling)
	}
}

func TestFindPreimage(t *testing.T) {
	s := NewSource(memorydb.New(), nil, nil)
	path := []byte{0xa, 0x5}
	key, ok := s.findPreimage(common.Hash{}, path, 20)
	if !ok || len(key) != 20 || !hasNibblePrefix(crypto.Keccak256(key), path) {
		t.Fatalf("key %x, %v", key, ok)
	}
	// The smallest counter wins, so the result is the same every time.
	fresh := NewSource(memorydb.New(), nil, nil)
	if again, _ := fresh.findPreimage(common.Hash{}, path, 20); !bytes.Equal(again, key) {
		t.Fatalf("search not deterministic: %x then %x", key, again)
	}
	slot, ok := s.findPreimage(common.Hash{1}, path, 32)
	if !ok || len(slot) != 32 || !hasNibblePrefix(crypto.Keccak256(slot), path) {
		t.Fatalf("slot %x, %v", slot, ok)
	}
	s.SiblingDepth = 1
	if again, ok := s.findPreimage(common.Hash{}, path, 20); !ok || !bytes.Equal(again, key) {
		t.Fatal("cached preimage not used")
	}
	if _, ok := s.findPreimage(common.Hash{}, []byte{1, 2}, 20); ok {
		t.Fatal("searched below the sibling depth")
	}
}

func TestHasNibblePrefix(t *testing.T) {
	h := []byte{0xab, 0xcd}
	for _, c := range []struct {
		path []byte
		want bool
	}{
		{nil, true}, {[]byte{0xa}, true}, {[]byte{0xa, 0xb, 0xc}, true}, {[]byte{0xb}, false}, {[]byte{0xa, 0xc}, false},
	} {
		if got := hasNibblePrefix(h, c.path); got != c.want {
			t.Errorf("hasNibblePrefix(%x, %x) = %v, want %v", h, c.path, got, c.want)
		}
	}
}
