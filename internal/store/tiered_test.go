package store_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"remote-cache/internal/store"
)

type countingStore struct {
	store.Store
	gets, puts, has atomic.Int64
	putErr          error
}

func (c *countingStore) Get(ctx context.Context, k string) (io.ReadCloser, int64, error) {
	c.gets.Add(1)
	return c.Store.Get(ctx, k)
}

func (c *countingStore) Has(ctx context.Context, k string) (bool, error) {
	c.has.Add(1)
	return c.Store.Has(ctx, k)
}

func (c *countingStore) Put(ctx context.Context, k string, r io.Reader, n int64) error {
	c.puts.Add(1)
	if c.putErr != nil {
		return c.putErr
	}
	return c.Store.Put(ctx, k, r, n)
}

type tierEnv struct {
	fast, backing *countingStore
	fastDisk      *store.DiskStore
	tier          *store.TieredStore
}

func newTier(t *testing.T, opts ...store.TieredOption) *tierEnv {
	t.Helper()
	fd, err := store.NewDiskStore(t.TempDir(), store.WithAccessTracking())
	if err != nil {
		t.Fatal(err)
	}
	bd, err := store.NewDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &tierEnv{fast: &countingStore{Store: fd}, backing: &countingStore{Store: bd}, fastDisk: fd}
	e.tier = store.NewTieredStore(e.fast, e.backing, opts...)
	return e
}

func readAll(t *testing.T, s store.Store, key string) []byte {
	t.Helper()
	rc, _, err := s.Get(context.Background(), key)
	if err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTieredGetFillsFastTier(t *testing.T) {
	e := newTier(t)
	want := []byte(strings.Repeat("payload ", 5000))
	if err := e.backing.Put(context.Background(), "cas/k1", bytes.NewReader(want), int64(len(want))); err != nil {
		t.Fatal(err)
	}
	e.backing.puts.Store(0)

	if got := readAll(t, e.tier, "cas/k1"); !bytes.Equal(got, want) {
		t.Fatal("first read differs")
	}
	if ok, _ := e.fast.Has(context.Background(), "cas/k1"); !ok {
		t.Fatal("fast tier not filled after a complete read")
	}
	if got := readAll(t, e.tier, "cas/k1"); !bytes.Equal(got, want) {
		t.Fatal("second read differs")
	}
	if n := e.backing.gets.Load(); n != 1 {
		t.Fatalf("backing gets: %d, want 1 (second read served from fast)", n)
	}
}

func TestTieredAbortedReadLeavesNoPartialFile(t *testing.T) {
	root := t.TempDir()
	fd, _ := store.NewDiskStore(filepath.Join(root, "fast"))
	bd, _ := store.NewDiskStore(t.TempDir())
	tier := store.NewTieredStore(fd, bd)
	data := bytes.Repeat([]byte("z"), 1<<20)
	if err := bd.Put(context.Background(), "k", bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}

	rc, _, err := tier.Get(context.Background(), "k")
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1000)
	if _, err := io.ReadFull(rc, buf); err != nil {
		t.Fatal(err)
	}
	rc.Close()

	if ok, _ := fd.Has(context.Background(), "k"); ok {
		t.Fatal("partial read published a fast-tier entry")
	}
	var leftovers []string
	_ = filepath.WalkDir(filepath.Join(root, "fast"), func(p string, d os.DirEntry, _ error) error {
		if d != nil && !d.IsDir() {
			leftovers = append(leftovers, p)
		}
		return nil
	})
	if len(leftovers) != 0 {
		t.Fatalf("files left behind: %v", leftovers)
	}
}

func TestTieredReadExactSizeThenCloseCommits(t *testing.T) {
	e := newTier(t)
	data := []byte("exactly this")
	_ = e.backing.Put(context.Background(), "k", bytes.NewReader(data), int64(len(data)))
	rc, size, err := e.tier.Get(context.Background(), "k")
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, size)
	if _, err := io.ReadFull(rc, buf); err != nil {
		t.Fatal(err)
	}
	rc.Close()
	if ok, _ := e.fast.Has(context.Background(), "k"); !ok {
		t.Fatal("fully read object not committed on Close")
	}
}

func TestTieredGetMissing(t *testing.T) {
	e := newTier(t)
	if _, _, err := e.tier.Get(context.Background(), "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
	if ok, err := e.tier.Has(context.Background(), "nope"); ok || err != nil {
		t.Fatalf("has: %v %v", ok, err)
	}
}

func TestTieredHasAsksBackingOnly(t *testing.T) {
	e := newTier(t)
	_ = e.fast.Put(context.Background(), "a", strings.NewReader("x"), 1)
	_ = e.backing.Put(context.Background(), "b", strings.NewReader("x"), 1)

	if ok, _ := e.tier.Has(context.Background(), "a"); ok {
		t.Fatal("a fast-only copy must not vouch for the object")
	}
	if ok, _ := e.tier.Has(context.Background(), "b"); !ok {
		t.Fatal("backing entry not found")
	}
}

func TestTieredPutBackingFirstAndFailureLeavesFastClean(t *testing.T) {
	e := newTier(t)
	e.backing.putErr = errors.New("s3 down")
	if err := e.tier.Put(context.Background(), "k", strings.NewReader("data"), 4); err == nil {
		t.Fatal("put must fail when the backing store fails")
	}
	if ok, _ := e.fast.Has(context.Background(), "k"); ok {
		t.Fatal("fast tier holds an entry the backing store rejected")
	}
	if e.fast.puts.Load() != 0 {
		t.Fatal("fast tier written before backing succeeded")
	}
}

func TestTieredPutAlreadyExistsPropagates(t *testing.T) {
	e := newTier(t)
	_ = e.tier.Put(context.Background(), "k", strings.NewReader("data"), 4)
	if err := e.tier.Put(context.Background(), "k", strings.NewReader("data"), 4); !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("got %v, want ErrAlreadyExists", err)
	}
}

func TestTieredPutSeekableFillsFast(t *testing.T) {
	e := newTier(t)
	f, err := os.CreateTemp(t.TempDir(), "body")
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("seekable body")
	f.Seek(0, io.SeekStart)
	if err := e.tier.Put(context.Background(), "k", f, 13); err != nil {
		t.Fatal(err)
	}
	if string(readAll(t, e.fast, "k")) != "seekable body" {
		t.Fatal("fast tier not populated from a seekable body")
	}
	if string(readAll(t, e.backing, "k")) != "seekable body" {
		t.Fatal("backing tier missing")
	}
}

func TestTieredPutStreamFillsOnFirstRead(t *testing.T) {
	e := newTier(t)
	r := io.MultiReader(strings.NewReader("stream body"))
	if err := e.tier.Put(context.Background(), "k", r, 11); err != nil {
		t.Fatal(err)
	}
	if ok, _ := e.fast.Has(context.Background(), "k"); ok {
		t.Fatal("non-seekable put must not fill the fast tier")
	}
	if string(readAll(t, e.tier, "k")) != "stream body" {
		t.Fatal("read-through failed")
	}
	if ok, _ := e.fast.Has(context.Background(), "k"); !ok {
		t.Fatal("first read did not fill")
	}
}

func TestTieredMaxObjectBytes(t *testing.T) {
	e := newTier(t, store.WithMaxObjectBytes(10))
	big := bytes.Repeat([]byte("b"), 11)
	_ = e.backing.Put(context.Background(), "big", bytes.NewReader(big), 11)
	small := []byte("small")
	_ = e.backing.Put(context.Background(), "small", bytes.NewReader(small), 5)

	readAll(t, e.tier, "big")
	readAll(t, e.tier, "small")
	if ok, _ := e.fast.Has(context.Background(), "big"); ok {
		t.Error("object above the limit was admitted")
	}
	if ok, _ := e.fast.Has(context.Background(), "small"); !ok {
		t.Error("object under the limit was not admitted")
	}
}

func TestTieredFastFailureDoesNotBreakReads(t *testing.T) {
	e := newTier(t)
	e.fast.putErr = errors.New("disk full")
	data := bytes.Repeat([]byte("d"), 300000)
	_ = e.backing.Put(context.Background(), "k", bytes.NewReader(data), int64(len(data)))
	if got := readAll(t, e.tier, "k"); !bytes.Equal(got, data) {
		t.Fatal("read corrupted when the fast tier rejects the fill")
	}
}

func TestTieredConcurrentReadsAndWrites(t *testing.T) {
	e := newTier(t)
	const n = 20
	datas := make([][]byte, n)
	for i := range datas {
		datas[i] = bytes.Repeat([]byte{byte('a' + i)}, 50000+i)
		if err := e.tier.Put(context.Background(), fmt.Sprintf("k%d", i), io.MultiReader(bytes.NewReader(datas[i])), int64(len(datas[i]))); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got := readAll(t, e.tier, fmt.Sprintf("k%d", i))
				if !bytes.Equal(got, datas[i]) {
					t.Errorf("k%d corrupted under concurrency", i)
				}
			}()
		}
	}
	wg.Wait()
}

func TestDiskStoreAccessTrackingBumpsMtime(t *testing.T) {
	root := t.TempDir()
	s, _ := store.NewDiskStore(root, store.WithAccessTracking())
	_ = s.Put(context.Background(), "abcd", strings.NewReader("x"), 1)
	p := filepath.Join(root, "ab", "abcd")
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(p, old, old)

	rc, _, _ := s.Get(context.Background(), "abcd")
	rc.Close()
	st, _ := os.Stat(p)
	if time.Since(st.ModTime()) > time.Minute {
		t.Fatalf("Get did not bump mtime: %v", st.ModTime())
	}

	_ = os.Chtimes(p, old, old)
	_, _ = s.Has(context.Background(), "abcd")
	st, _ = os.Stat(p)
	if time.Since(st.ModTime()) > time.Minute {
		t.Fatalf("Has did not bump mtime: %v", st.ModTime())
	}

	plain, _ := store.NewDiskStore(root)
	_ = os.Chtimes(p, old, old)
	rc, _, _ = plain.Get(context.Background(), "abcd")
	rc.Close()
	st, _ = os.Stat(p)
	if time.Since(st.ModTime()) < time.Minute {
		t.Fatal("untracked store must not touch files")
	}
}

type commitThenFailStore struct{ store.Store }

func (c commitThenFailStore) Put(ctx context.Context, k string, r io.Reader, n int64) error {
	if err := c.Store.Put(ctx, k, r, n); err != nil {
		return err
	}
	return errors.New("client went away after commit")
}

func TestTieredFailedBackingPutDropsStaleFastCopy(t *testing.T) {
	ctx := context.Background()
	fd, _ := store.NewDiskStore(t.TempDir())
	bd, _ := store.NewDiskStore(t.TempDir())
	if err := fd.Put(ctx, "k", strings.NewReader("old"), 3); err != nil {
		t.Fatal(err)
	}
	tier := store.NewTieredStore(fd, commitThenFailStore{bd})
	if err := tier.Put(ctx, "k", strings.NewReader("new"), 3); err == nil {
		t.Fatal("expected backing error")
	}
	if ok, _ := fd.Has(ctx, "k"); ok {
		t.Fatal("stale fast copy kept after failed backing put")
	}
}
