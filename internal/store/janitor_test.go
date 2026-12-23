package store_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"remote-cache/internal/store"
)

func putAged(t *testing.T, s *store.DiskStore, root, key string, size int, age time.Duration) {
	t.Helper()
	if err := s.Put(context.Background(), key, bytes.NewReader(bytes.Repeat([]byte("x"), size)), int64(size)); err != nil {
		t.Fatal(err)
	}
	var p string
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, _ error) error {
		if d != nil && !d.IsDir() && d.Name() == filepath.Base(key) {
			p = path
		}
		return nil
	})
	when := time.Now().Add(-age)
	if err := os.Chtimes(p, when, when); err != nil {
		t.Fatal(err)
	}
}

func TestJanitorEvictsLeastRecentlyReadFirst(t *testing.T) {
	rootA, rootB := t.TempDir(), t.TempDir()
	a, _ := store.NewDiskStore(rootA, store.WithAccessTracking())
	b, _ := store.NewDiskStore(rootB, store.WithAccessTracking())
	putAged(t, a, rootA, "cas/aaaa", 100, 5*time.Hour)
	putAged(t, b, rootB, "cas/bbbb", 100, 4*time.Hour)
	putAged(t, a, rootA, "cas/cccc", 100, 3*time.Hour)
	putAged(t, b, rootB, "cas/dddd", 100, 2*time.Hour)

	rc, _, err := a.Get(context.Background(), "cas/aaaa")
	if err != nil {
		t.Fatal(err)
	}
	rc.Close()

	j := store.NewJanitor(250, nil, a, b)
	removed := j.Sweep()
	if removed != 200 {
		t.Fatalf("removed %d bytes, want 200 (down to 90%% of the cap: 225 -> two files)", removed)
	}
	for key, st := range map[string]*store.DiskStore{"cas/aaaa": a, "cas/dddd": b} {
		if ok, _ := st.Has(context.Background(), key); !ok {
			t.Errorf("%s evicted but was the most recently read", key)
		}
	}
	for key, st := range map[string]*store.DiskStore{"cas/bbbb": b, "cas/cccc": a} {
		if ok, _ := st.Has(context.Background(), key); ok {
			t.Errorf("%s survived", key)
		}
	}
	if j.Sweep() != 0 {
		t.Error("second sweep under the cap removed more")
	}
}

func TestJanitorUnderCapKeepsEverything(t *testing.T) {
	root := t.TempDir()
	s, _ := store.NewDiskStore(root)
	putAged(t, s, root, "k1", 100, time.Hour)
	if n := store.NewJanitor(1000, nil, s).Sweep(); n != 0 {
		t.Fatalf("removed %d bytes under the cap", n)
	}
}

func TestJanitorIgnoresFreshTempFilesAndRemovesStale(t *testing.T) {
	root := t.TempDir()
	s, _ := store.NewDiskStore(root)
	putAged(t, s, root, "kkkk", 100, time.Hour)
	_ = os.MkdirAll(filepath.Join(root, "kk"), 0o755)
	fresh := filepath.Join(root, "kk", ".tmp-fresh")
	stale := filepath.Join(root, "kk", ".tmp-stale")
	_ = os.WriteFile(fresh, bytes.Repeat([]byte("t"), 500), 0o644)
	_ = os.WriteFile(stale, []byte("t"), 0o644)
	old := time.Now().Add(-3 * time.Hour)
	_ = os.Chtimes(stale, old, old)

	store.NewJanitor(100, nil, s).Sweep()
	if _, err := os.Stat(fresh); err != nil {
		t.Error("an in-flight temp file was removed")
	}
	if _, err := os.Stat(stale); err == nil {
		t.Error("stale temp file survived")
	}
	if ok, _ := s.Has(context.Background(), "kkkk"); !ok {
		t.Error("real entry within the cap was evicted because of a temp file")
	}
}

func TestJanitorConcurrentReadsWritesAndEviction(t *testing.T) {
	root := t.TempDir()
	s, _ := store.NewDiskStore(root, store.WithAccessTracking())
	const cap = 20 * 1024
	j := store.NewJanitor(cap, nil, s)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { j.Run(ctx, 5*time.Millisecond); close(done) }()

	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				key := fmt.Sprintf("cas/%04d%04d", w, i)
				data := bytes.Repeat([]byte{byte(i)}, 2048)
				if err := s.Put(context.Background(), key, bytes.NewReader(data), int64(len(data))); err != nil {
					t.Errorf("put: %v", err)
					return
				}
				for _, k := range []string{key, fmt.Sprintf("cas/%04d%04d", w, i/2)} {
					rc, size, err := s.Get(context.Background(), k)
					if err != nil {
						continue
					}
					got, err := io.ReadAll(rc)
					rc.Close()
					if err != nil || int64(len(got)) != size {
						t.Errorf("read of a possibly evicted file failed: %v (%d/%d)", err, len(got), size)
					}
				}
			}
		}()
	}
	wg.Wait()
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done

	j.Sweep()
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, _ error) error {
		if d != nil && !d.IsDir() {
			info, _ := d.Info()
			total += info.Size()
		}
		return nil
	})
	if total > cap {
		t.Fatalf("disk usage %d over cap %d after eviction", total, cap)
	}
}

func TestJanitorDoesNotCountReservationsTwice(t *testing.T) {
	root := t.TempDir()
	s, _ := store.NewDiskStore(root, store.WithAccessTracking())
	for i := range 5 {
		putAged(t, s, root, fmt.Sprintf("cas/f%03d", i), 100, time.Duration(5-i)*time.Hour)
	}
	j := store.NewJanitor(1000, nil, s)
	j.Sweep()
	if _, ok := j.Reserve(400); !ok {
		t.Fatal("reserve 400 refused")
	}
	if _, ok := j.Reserve(200); ok {
		t.Fatal("reserve 200 should not fit yet")
	}
	if removed := j.Sweep(); removed != 100 {
		t.Fatalf("removed %d bytes, want 100", removed)
	}
}
