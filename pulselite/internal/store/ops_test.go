package store

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func openStore(t *testing.T, dir string) *GenStore {
	t.Helper()
	g, err := OpenGenStore(dir, capBytes, 16)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func wantValue(t *testing.T, g *GenStore, k, want []byte) {
	t.Helper()
	v, err := g.Get(k)
	if err != nil {
		t.Fatalf("get %q: %v", k, err)
	}
	if !bytes.Equal(v, want) {
		t.Fatalf("get %q = %q, want %q", k, v, want)
	}
}

func wantMissing(t *testing.T, g *GenStore, k []byte) {
	t.Helper()
	if v, err := g.Get(k); !errors.Is(err, errNotFound) || v != nil {
		t.Fatalf("get %q = %q, %v; want nil, %v", k, v, err, errNotFound)
	}
}

// TestHasPresentKey reports a stored key as present, in either generation.
func TestHasPresentKey(t *testing.T) {
	g := openStore(t, t.TempDir())
	defer g.Close()
	if err := g.Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	if ok, err := g.Has([]byte("k")); !ok || err != nil {
		t.Fatalf("Has(current) = %v, %v; want true, nil", ok, err)
	}
	g.Rotate()
	if ok, err := g.Has([]byte("k")); !ok || err != nil {
		t.Fatalf("Has(previous) = %v, %v; want true, nil", ok, err)
	}
	if ok, err := g.Has([]byte("nope")); ok || err != nil {
		t.Fatalf("Has(missing) = %v, %v; want false, nil", ok, err)
	}
}

// TestPromotedKeySurvivesNextRotation copies a previous-generation hit into
// the current generation, so it outlives the rotation that drops the old one.
func TestPromotedKeySurvivesNextRotation(t *testing.T) {
	g := openStore(t, t.TempDir())
	defer g.Close()
	g.Put([]byte("hot"), []byte("1"))
	g.Put([]byte("cold"), []byte("2"))
	g.Rotate()
	wantValue(t, g, []byte("hot"), []byte("1"))
	g.Rotate()
	wantValue(t, g, []byte("hot"), []byte("1"))
	wantMissing(t, g, []byte("cold"))
}

// TestStat names both generation ids, the logical size and the cap.
func TestStat(t *testing.T) {
	g := openStore(t, t.TempDir())
	defer g.Close()
	g.Put([]byte("ab"), []byte("cde"))
	// Open accounts the files pebble already created on disk.
	size := g.LogicalBytes()
	st, err := g.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("generations cur=1 prev=0 bytes=%d cap=%d", size, capBytes); st != want {
		t.Fatalf("stat %q, want %q", st, want)
	}
	g.Rotate()
	st, _ = g.Stat()
	if want := fmt.Sprintf("generations cur=2 prev=1 bytes=%d cap=%d", size, capBytes); st != want {
		t.Fatalf("stat %q, want %q", st, want)
	}
	if g.Cap() != capBytes {
		t.Fatalf("cap %d, want %d", g.Cap(), capBytes)
	}
}

// TestDeleteRangeBothGenerations removes [start, end) from the current and
// the previous generation and keeps keys outside the range.
func TestDeleteRangeBothGenerations(t *testing.T) {
	g := openStore(t, t.TempDir())
	defer g.Close()
	g.Put([]byte("a"), []byte("1"))
	g.Put([]byte("b"), []byte("2"))
	g.Rotate()
	g.Put([]byte("c"), []byte("3"))
	g.Put([]byte("d"), []byte("4"))
	if err := g.DeleteRange([]byte("b"), []byte("d")); err != nil {
		t.Fatal(err)
	}
	wantMissing(t, g, []byte("b"))
	wantMissing(t, g, []byte("c"))
	wantValue(t, g, []byte("a"), []byte("1"))
	wantValue(t, g, []byte("d"), []byte("4"))
}

// TestDeleteRangeCurrentOnly works before any rotation, with no previous
// generation.
func TestDeleteRangeCurrentOnly(t *testing.T) {
	g := openStore(t, t.TempDir())
	defer g.Close()
	g.Put([]byte("a"), []byte("1"))
	g.Put([]byte("b"), []byte("2"))
	if err := g.DeleteRange([]byte("a"), []byte("b")); err != nil {
		t.Fatal(err)
	}
	wantMissing(t, g, []byte("a"))
	wantValue(t, g, []byte("b"), []byte("2"))
}

// TestIteratorCurrentGenerationOnly iterates the current generation and
// does not see keys that live only in the previous one.
func TestIteratorCurrentGenerationOnly(t *testing.T) {
	g := openStore(t, t.TempDir())
	defer g.Close()
	g.Put([]byte("p-old"), []byte("0"))
	g.Rotate()
	g.Put([]byte("p-1"), []byte("1"))
	g.Put([]byte("p-2"), []byte("2"))
	g.Put([]byte("q-1"), []byte("3"))
	it := g.NewIterator([]byte("p-"), nil)
	defer it.Release()
	var got []string
	for it.Next() {
		got = append(got, string(it.Key())+"="+string(it.Value()))
	}
	if err := it.Error(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"p-1=1", "p-2=2"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("iterated %v, want %v", got, want)
	}
}

// TestSyncAndCompact pass through to the current generation without
// changing the stored data.
func TestSyncAndCompact(t *testing.T) {
	g := openStore(t, t.TempDir())
	defer g.Close()
	g.Put([]byte("k"), []byte("v"))
	if err := g.SyncKeyValue(); err != nil {
		t.Fatal(err)
	}
	if err := g.Compact(nil, nil); err != nil {
		t.Fatal(err)
	}
	wantValue(t, g, []byte("k"), []byte("v"))
}

// TestBatchOperations covers batch puts, deletes, size accounting, reset
// and replay.
func TestBatchOperations(t *testing.T) {
	g := openStore(t, t.TempDir())
	defer g.Close()
	g.Put([]byte("gone"), []byte("x"))
	b := g.NewBatchWithSize(1024)
	k, v := []byte("k1"), []byte("v1")
	b.Put(k, v)
	// The batch keeps its own copy of the key and value.
	k[0], v[0] = 'X', 'X'
	b.Put([]byte("k2"), nil)
	b.Delete([]byte("gone"))
	if got := b.ValueSize(); got != 4+2+4 {
		t.Fatalf("value size %d, want 10", got)
	}
	before := g.LogicalBytes()
	if err := b.Write(); err != nil {
		t.Fatal(err)
	}
	wantValue(t, g, []byte("k1"), []byte("v1"))
	wantMissing(t, g, []byte("gone"))
	// A nil value is stored as an empty one.
	wantValue(t, g, []byte("k2"), []byte{})
	// Only puts add to the logical size.
	if got := g.LogicalBytes() - before; got != 4+2 {
		t.Fatalf("logical bytes grew by %d, want 6", got)
	}

	var rec recorder
	if err := b.Replay(&rec); err != nil {
		t.Fatal(err)
	}
	if want := []string{"put k1=v1", "put k2=", "del gone"}; fmt.Sprint(rec.ops) != fmt.Sprint(want) {
		t.Fatalf("replayed %v, want %v", rec.ops, want)
	}

	b.Reset()
	if b.ValueSize() != 0 {
		t.Fatalf("value size %d after reset, want 0", b.ValueSize())
	}
	rec.ops = nil
	if err := b.Replay(&rec); err != nil || len(rec.ops) != 0 {
		t.Fatalf("replay after reset: %v, %v", rec.ops, err)
	}
}

// TestBatchDeleteRange deletes straight through to the store, without
// waiting for Write.
func TestBatchDeleteRange(t *testing.T) {
	g := openStore(t, t.TempDir())
	defer g.Close()
	g.Put([]byte("a"), []byte("1"))
	g.Put([]byte("b"), []byte("2"))
	b := g.NewBatch()
	if err := b.DeleteRange([]byte("a"), []byte("b")); err != nil {
		t.Fatal(err)
	}
	wantMissing(t, g, []byte("a"))
	wantValue(t, g, []byte("b"), []byte("2"))
	if b.ValueSize() != 0 {
		t.Fatalf("value size %d, want 0", b.ValueSize())
	}
}

// TestBatchReplayStopsOnError returns the first writer error and does not
// replay later operations.
func TestBatchReplayStopsOnError(t *testing.T) {
	g := openStore(t, t.TempDir())
	defer g.Close()
	b := g.NewBatch()
	b.Put([]byte("a"), []byte("1"))
	b.Delete([]byte("b"))
	b.Put([]byte("c"), []byte("3"))

	errPut := errors.New("put refused")
	rec := recorder{failPut: errPut}
	if err := b.Replay(&rec); !errors.Is(err, errPut) {
		t.Fatalf("replay err %v, want %v", err, errPut)
	}
	if len(rec.ops) != 0 {
		t.Fatalf("replayed %v after the failure", rec.ops)
	}

	errDel := errors.New("delete refused")
	rec = recorder{failDel: errDel}
	if err := b.Replay(&rec); !errors.Is(err, errDel) {
		t.Fatalf("replay err %v, want %v", err, errDel)
	}
	if want := []string{"put a=1"}; fmt.Sprint(rec.ops) != fmt.Sprint(want) {
		t.Fatalf("replayed %v, want %v", rec.ops, want)
	}
}

// TestClosedStore rejects reads and writes after Close; a second Close and a
// Rotate on a closed store do nothing.
func TestClosedStore(t *testing.T) {
	dir := t.TempDir()
	g := openStore(t, dir)
	g.Put([]byte("k"), []byte("v"))
	b := g.NewBatch()
	b.Put([]byte("b"), []byte("v"))
	g.Rotate()
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	const closed = "store closed"
	if _, err := g.Get([]byte("k")); err == nil || err.Error() != closed {
		t.Fatalf("get err %v, want %q", err, closed)
	}
	if ok, err := g.Has([]byte("k")); ok || err != nil {
		t.Fatalf("Has = %v, %v; want false, nil", ok, err)
	}
	if err := g.Put([]byte("k"), []byte("v")); err == nil || err.Error() != closed {
		t.Fatalf("put err %v, want %q", err, closed)
	}
	if err := g.Delete([]byte("k")); err == nil || err.Error() != closed {
		t.Fatalf("delete err %v, want %q", err, closed)
	}
	if err := b.Write(); err == nil || err.Error() != closed {
		t.Fatalf("batch write err %v, want %q", err, closed)
	}
	g.Rotate()
	if g.curID != 2 || g.prevID != 1 {
		t.Fatalf("rotate on a closed store moved generations to cur=%d prev=%d", g.curID, g.prevID)
	}
	if err := g.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
}

// TestCloseWithoutPreviousGeneration closes a store that never rotated.
func TestCloseWithoutPreviousGeneration(t *testing.T) {
	g := openStore(t, t.TempDir())
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Get([]byte("k")); err == nil || err.Error() != "store closed" {
		t.Fatalf("get err %v, want store closed", err)
	}
}

// TestReopenKeepsTwoNewestGenerations removes stale generations on open and
// ignores entries that are not generation directories.
func TestReopenKeepsTwoNewestGenerations(t *testing.T) {
	dir := t.TempDir()
	for _, id := range []uint64{1, 2, 3} {
		g := &GenStore{dir: dir}
		if err := os.MkdirAll(g.genDir(id), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"gen-abc", "other"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "gen-00000009"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	g := openStore(t, dir)
	defer g.Close()
	if g.curID != 3 || g.prevID != 2 {
		t.Fatalf("opened cur=%d prev=%d, want cur=3 prev=2", g.curID, g.prevID)
	}
	if _, err := os.Stat(g.genDir(1)); !os.IsNotExist(err) {
		t.Fatalf("stale generation 1 still on disk: %v", err)
	}
	for _, name := range []string{"gen-abc", "other", "gen-00000009"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("%s removed: %v", name, err)
		}
	}
}

// TestReopenServesPreviousGeneration reopens a store with two generations
// and serves keys from both.
func TestReopenServesPreviousGeneration(t *testing.T) {
	dir := t.TempDir()
	g := openStore(t, dir)
	g.Put([]byte("old"), []byte("1"))
	g.Rotate()
	g.Put([]byte("new"), []byte("2"))
	g.Close()

	g = openStore(t, dir)
	defer g.Close()
	if g.curID != 2 || g.prevID != 1 {
		t.Fatalf("opened cur=%d prev=%d, want cur=2 prev=1", g.curID, g.prevID)
	}
	wantValue(t, g, []byte("old"), []byte("1"))
	wantValue(t, g, []byte("new"), []byte("2"))
	if g.LogicalBytes() == 0 {
		t.Fatal("reopened store accounts no bytes")
	}
}

// TestOpenOnRegularFile fails when the cache path is a regular file.
func TestOpenOnRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	g, err := OpenGenStore(path, capBytes, 16)
	if err == nil || g != nil {
		t.Fatalf("open on a file = %v, %v; want an error", g, err)
	}
	var pe *os.PathError
	if !errors.As(err, &pe) || pe.Path != path {
		t.Fatalf("open err %v, want a path error for %s", err, path)
	}
}

// TestOpenUnreadableDir fails when the cache directory cannot be listed.
func TestOpenUnreadableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can list any directory")
	}
	dir := filepath.Join(t.TempDir(), "cache")
	if err := os.Mkdir(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	g, err := OpenGenStore(dir, capBytes, 16)
	if !errors.Is(err, os.ErrPermission) || g != nil {
		t.Fatalf("open = %v, %v; want a permission error", g, err)
	}
}

// TestOpenUnopenableCurrentGeneration fails when the current generation
// cannot be opened.
func TestOpenUnopenableCurrentGeneration(t *testing.T) {
	dir := t.TempDir()
	gen := (&GenStore{dir: dir}).genDir(1)
	// A directory in place of the lock file fails for root too.
	if err := os.MkdirAll(filepath.Join(gen, "LOCK"), 0o755); err != nil {
		t.Fatal(err)
	}
	g, err := OpenGenStore(dir, capBytes, 16)
	if err == nil || g != nil {
		t.Fatalf("open = %v, %v; want an error", g, err)
	}
}

// TestOpenUnopenablePreviousGeneration fails when the previous generation
// cannot be opened, and releases the current one so it can be reopened.
func TestOpenUnopenablePreviousGeneration(t *testing.T) {
	dir := t.TempDir()
	g := openStore(t, dir)
	g.Rotate()
	g.Put([]byte("k"), []byte("v"))
	g.Close()
	lock := filepath.Join(g.genDir(1), "LOCK")
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(lock, 0o755); err != nil {
		t.Fatal(err)
	}
	if g, err := OpenGenStore(dir, capBytes, 16); err == nil || g != nil {
		t.Fatalf("open = %v, %v; want an error", g, err)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	g = openStore(t, dir)
	defer g.Close()
	wantValue(t, g, []byte("k"), []byte("v"))
}

// TestRotationFailureKeepsCurrentGeneration keeps serving from the current
// generation when the next one cannot be created.
func TestRotationFailureKeepsCurrentGeneration(t *testing.T) {
	dir := t.TempDir()
	g := openStore(t, dir)
	defer g.Close()
	g.Put([]byte("k"), []byte("v"))
	before := g.LogicalBytes()
	// A regular file where the next generation directory would go.
	if err := os.WriteFile(g.genDir(2), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	g.Rotate()
	if g.curID != 1 || g.prevID != 0 || g.prev != nil {
		t.Fatalf("after failed rotation cur=%d prev=%d", g.curID, g.prevID)
	}
	if g.LogicalBytes() != before {
		t.Fatalf("logical bytes %d, want %d", g.LogicalBytes(), before)
	}
	wantValue(t, g, []byte("k"), []byte("v"))
	if err := g.Put([]byte("k2"), []byte("v2")); err != nil {
		t.Fatal(err)
	}
	wantValue(t, g, []byte("k2"), []byte("v2"))
}

// TestOpenRotatesOversizedGeneration rotates on open when the current
// generation is already over half the cap.
func TestOpenRotatesOversizedGeneration(t *testing.T) {
	dir := t.TempDir()
	g, err := OpenGenStore(dir, 1<<40, 16)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		g.Put(key(i), value(1000))
	}
	g.Close()
	g, err = OpenGenStore(dir, 1024, 16)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if g.curID != 2 || g.prevID != 1 {
		t.Fatalf("opened cur=%d prev=%d, want cur=2 prev=1", g.curID, g.prevID)
	}
	if v, err := g.Get(key(199)); err != nil || len(v) != 1000 {
		t.Fatalf("key from the rotated generation: %d bytes, %v", len(v), err)
	}
}

// TestCloneNil keeps nil as nil and copies everything else.
func TestCloneNil(t *testing.T) {
	if c := clone(nil); c != nil {
		t.Fatalf("clone(nil) = %v, want nil", c)
	}
	src := []byte{}
	if c := clone(src); c == nil || len(c) != 0 {
		t.Fatalf("clone(empty) = %v, want an empty non-nil slice", c)
	}
}

type recorder struct {
	ops              []string
	failPut, failDel error
}

func (r *recorder) Put(k, v []byte) error {
	if r.failPut != nil {
		return r.failPut
	}
	r.ops = append(r.ops, "put "+string(k)+"="+string(v))
	return nil
}

func (r *recorder) Delete(k []byte) error {
	if r.failDel != nil {
		return r.failDel
	}
	r.ops = append(r.ops, "del "+string(k))
	return nil
}
