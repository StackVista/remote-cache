package store_test

import (
	"bytes"
	"context"
	"errors"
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

func disk(t *testing.T, root string, opts ...store.DiskOption) *store.DiskStore {
	t.Helper()
	d, err := store.NewDiskStore(root, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func content(t *testing.T, s store.Store, key string) string {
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
	return string(b)
}

func isAction(key string) bool { return !strings.HasPrefix(key, "bazel/action/") }

func TestTieredHeadReflectsExpiredBacking(t *testing.T) {
	root := t.TempDir()
	f, b := disk(t, filepath.Join(root, "fast")), disk(t, filepath.Join(root, "backing"))
	tier := store.NewTieredStore(f, b)
	key := "bazel/blob/aaaaaaaa"
	if err := tier.Put(context.Background(), key, bytes.NewReader([]byte("blob")), 4); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "backing")); err != nil {
		t.Fatal(err)
	}
	if ok, _ := f.Has(context.Background(), key); !ok {
		t.Fatal("setup: fast copy expected")
	}
	if ok, err := tier.Has(context.Background(), key); ok || err != nil {
		t.Fatalf("HEAD answered %v (%v) although the backing store lost the blob", ok, err)
	}
}

func TestTieredActionKeysBypassFastTier(t *testing.T) {
	root := t.TempDir()
	f, b := disk(t, filepath.Join(root, "fast")), disk(t, filepath.Join(root, "backing"))
	tier := store.NewTieredStore(f, b, store.WithCacheable(isAction))
	key := "bazel/action/aaaaaaaa"
	if err := tier.Put(context.Background(), key, bytes.NewReader([]byte("old result")), 10); err != nil {
		t.Fatal(err)
	}
	if got := content(t, tier, key); got != "old result" {
		t.Fatal(got)
	}
	if ok, _ := f.Has(context.Background(), key); ok {
		t.Fatal("action result reached the fast tier")
	}
	if err := os.RemoveAll(filepath.Join(root, "backing")); err != nil {
		t.Fatal(err)
	}
	if err := tier.Put(context.Background(), key, bytes.NewReader([]byte("new result")), 10); err != nil {
		t.Fatal(err)
	}
	if got := content(t, tier, key); got != "new result" {
		t.Fatalf("tier serves %q after the backing store was repopulated", got)
	}
	if err := tier.Replace(context.Background(), key, bytes.NewReader([]byte("third")), 5); err != nil {
		t.Fatal(err)
	}
	if got := content(t, tier, key); got != "third" {
		t.Fatalf("replace not visible: %q", got)
	}
}

func TestTieredRefreshesStaleFastCopyAfterBackingExpiry(t *testing.T) {
	root := t.TempDir()
	f, b := disk(t, filepath.Join(root, "fast")), disk(t, filepath.Join(root, "backing"))
	tier := store.NewTieredStore(f, b)
	key := "nx/aaaaaaaa"
	_ = tier.Put(context.Background(), key, bytes.NewReader([]byte("old")), 3)
	_ = os.RemoveAll(filepath.Join(root, "backing"))
	if err := tier.Put(context.Background(), key, bytes.NewReader([]byte("new")), 3); err != nil {
		t.Fatal(err)
	}
	if got, want := content(t, tier, key), content(t, b, key); got != want {
		t.Fatalf("tier %q disagrees with backing %q", got, want)
	}
	_ = os.RemoveAll(filepath.Join(root, "backing"))
	if err := tier.Put(context.Background(), key, io.MultiReader(strings.NewReader("newer")), 5); err != nil {
		t.Fatal(err)
	}
	if got, want := content(t, tier, key), content(t, b, key); got != want {
		t.Fatalf("after a streamed put, tier %q disagrees with backing %q", got, want)
	}
}

func TestDiskStoreCreateIfAbsentIsAtomic(t *testing.T) {
	s := disk(t, t.TempDir())
	const n = 64
	var wins atomic.Int64
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			body := strings.Repeat(string(rune('a'+i%26)), 4096) + string(rune('0'+i%10))
			err := s.Put(context.Background(), "nx/racekey", strings.NewReader(body), int64(len(body)))
			switch {
			case err == nil:
				wins.Add(1)
			case !errors.Is(err, store.ErrAlreadyExists):
				t.Errorf("put: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d writers reported success for one key", wins.Load())
	}
}

func TestDiskStoreReplaceIsAtomicForReaders(t *testing.T) {
	s := disk(t, t.TempDir())
	a, b := strings.Repeat("a", 1<<16), strings.Repeat("b", 1<<16)
	_ = s.Put(context.Background(), "k", strings.NewReader(a), int64(len(a)))
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			body := a
			if i%2 == 0 {
				body = b
			}
			if err := s.Replace(context.Background(), "k", strings.NewReader(body), int64(len(body))); err != nil {
				t.Errorf("replace: %v", err)
				return
			}
		}
	}()
	for i := 0; i < 300; i++ {
		got := content(t, s, "k")
		if got != a && got != b {
			t.Fatalf("reader saw a torn entry (%d bytes)", len(got))
		}
	}
	close(stop)
	wg.Wait()
}

func TestTieredSingleFlightFill(t *testing.T) {
	root := t.TempDir()
	fd := disk(t, filepath.Join(root, "fast"))
	bd := disk(t, filepath.Join(root, "backing"))
	fast := &countingStore{Store: fd}
	tier := store.NewTieredStore(fast, bd)
	data := bytes.Repeat([]byte("s"), 100000)
	_ = bd.Put(context.Background(), "k", bytes.NewReader(data), int64(len(data)))

	var readers []io.ReadCloser
	for i := 0; i < 8; i++ {
		rc, _, err := tier.Get(context.Background(), "k")
		if err != nil {
			t.Fatal(err)
		}
		readers = append(readers, rc)
	}
	for _, rc := range readers {
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("reader corrupted: %v", err)
		}
	}
	if n := fast.puts.Load(); n != 1 {
		t.Fatalf("%d concurrent fills for one key, want 1", n)
	}
	if ok, _ := fd.Has(context.Background(), "k"); !ok {
		t.Fatal("the single fill did not complete")
	}
}

func TestTieredFillsReserveCapacityAndRelease(t *testing.T) {
	root := t.TempDir()
	f := disk(t, filepath.Join(root, "fast"), store.WithAccessTracking())
	b := disk(t, filepath.Join(root, "backing"))
	j := store.NewJanitor(3000, nil, f)
	tier := store.NewTieredStore(f, b, store.WithReserver(j))
	for _, k := range []string{"k1", "k2"} {
		d := bytes.Repeat([]byte(k), 1000)
		_ = b.Put(context.Background(), k, bytes.NewReader(d), int64(len(d)))
	}

	r1, _, _ := tier.Get(context.Background(), "k1")
	if _, err := io.ReadFull(r1, make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	r2, _, err := tier.Get(context.Background(), "k2")
	if err != nil {
		t.Fatal(err)
	}
	got2, err := io.ReadAll(r2)
	r2.Close()
	if err != nil || len(got2) != 2000 {
		t.Fatalf("a read without capacity must still be served: %v %d", err, len(got2))
	}
	if ok, _ := f.Has(context.Background(), "k2"); ok {
		t.Fatal("fill admitted beyond the reserved capacity")
	}
	if _, err := io.Copy(io.Discard, r1); err != nil {
		t.Fatal(err)
	}
	r1.Close()
	if ok, _ := f.Has(context.Background(), "k1"); !ok {
		t.Fatal("first fill lost")
	}

	if rel, ok := j.Reserve(1000); !ok {
		t.Fatal("reservation not released after the fill completed")
	} else {
		rel()
	}
}

func TestTieredAbortedFillReleasesReservation(t *testing.T) {
	root := t.TempDir()
	f := disk(t, filepath.Join(root, "fast"))
	b := disk(t, filepath.Join(root, "backing"))
	j := store.NewJanitor(3000, nil, f)
	tier := store.NewTieredStore(f, b, store.WithReserver(j))
	d := bytes.Repeat([]byte("z"), 2000)
	_ = b.Put(context.Background(), "k", bytes.NewReader(d), 2000)
	r, _, _ := tier.Get(context.Background(), "k")
	if _, err := io.ReadFull(r, make([]byte, 10)); err != nil {
		t.Fatal(err)
	}
	if _, ok := j.Reserve(2000); ok {
		t.Fatal("in-flight fill not counted")
	}
	r.Close()
	rel, ok := j.Reserve(3000)
	if !ok {
		t.Fatal("reservation not released after an aborted fill")
	}
	rel()
}

func TestJanitorCountsReservedBytes(t *testing.T) {
	root := t.TempDir()
	s := disk(t, root)
	for i, k := range []string{"k1", "k2", "k3"} {
		putAged(t, s, root, k, 100, time.Duration(3-i)*time.Hour)
	}
	j := store.NewJanitor(1000, nil, s)
	if j.Sweep() != 0 {
		t.Fatal("300 bytes under a 1000 byte cap must not evict")
	}
	rel, ok := j.Reserve(650)
	if !ok {
		t.Fatal("reserve")
	}
	defer rel()
	if _, ok := j.Reserve(100); ok {
		t.Fatal("reservations must count against the cap")
	}
	if removed := j.Sweep(); removed != 100 {
		t.Fatalf("removed %d, want 100: just enough room for the reserved and the refused bytes", removed)
	}
	if r, ok := j.Reserve(100); !ok {
		t.Fatal("a refused reservation must fit after the sweep")
	} else {
		r()
	}
}

func TestJanitorEvictsUnderPressureEvenBelowCap(t *testing.T) {
	root := t.TempDir()
	s := disk(t, root)
	for i, k := range []string{"k1", "k2", "k3"} {
		putAged(t, s, root, k, 300, time.Duration(3-i)*time.Hour)
	}
	j := store.NewJanitor(1000, nil, s)
	j.Sweep()
	if _, ok := j.Reserve(200); ok {
		t.Fatal("setup: 900+200 exceeds the cap")
	}
	if removed := j.Sweep(); removed != 300 {
		t.Fatalf("removed %d, want the oldest 300", removed)
	}
	if r, ok := j.Reserve(200); !ok {
		t.Fatal("room not made")
	} else {
		r()
	}
}

func TestJanitorBoundsInflightFills(t *testing.T) {
	root := t.TempDir()
	f := disk(t, filepath.Join(root, "fast"))
	b := disk(t, filepath.Join(root, "backing"))
	j := store.NewJanitor(4096, nil, f)
	tier := store.NewTieredStore(f, b, store.WithMaxObjectBytes(2048), store.WithReserver(j))
	data := bytes.Repeat([]byte("x"), 2048)
	for i := 0; i < 8; i++ {
		k := string(rune('a'+i)) + "key"
		_ = b.Put(context.Background(), k, bytes.NewReader(data), 2048)
		r, _, err := tier.Get(context.Background(), k)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if _, err := io.ReadFull(r, make([]byte, 1024)); err != nil {
			t.Fatal(err)
		}
	}
	j.Sweep()
	var total int64
	_ = filepath.WalkDir(filepath.Join(root, "fast"), func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, e := d.Info(); e == nil {
				total += info.Size()
			}
		}
		return nil
	})
	if total > 4096 {
		t.Fatalf("in-flight disk use %d exceeds the cap", total)
	}
}
