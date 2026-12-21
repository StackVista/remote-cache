package store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func putBytes(t *testing.T, s *DiskStore, key string, n int, age time.Duration) {
	t.Helper()
	if err := s.Put(context.Background(), key, bytes.NewReader(bytes.Repeat([]byte("x"), n)), int64(n)); err != nil {
		t.Fatal(err)
	}
	_, p, _ := s.path(key)
	when := time.Now().Add(-age)
	if err := os.Chtimes(p, when, when); err != nil {
		t.Fatal(err)
	}
}

func has(t *testing.T, s *DiskStore, key string) bool {
	t.Helper()
	ok, err := s.Has(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestEvictFirstStoreGoesBeforeOlderFilesOfOthers(t *testing.T) {
	root := t.TempDir()
	main, _ := NewDiskStore(filepath.Join(root, "main"))
	pr, _ := NewDiskStore(filepath.Join(root, "pr"), WithEvictFirst())
	putBytes(t, main, "bazel/blob/m-oldest", 100, 10*time.Hour)
	putBytes(t, main, "bazel/blob/m-old", 100, 9*time.Hour)
	putBytes(t, pr, "bazel/blob/p-new", 100, time.Minute)
	putBytes(t, pr, "bazel/blob/p-newer", 100, time.Second)

	removed := NewJanitor(380, nil, main, pr).Sweep()
	if removed != 100 {
		t.Fatalf("removed %d bytes, want 100 (400 down to 90%% of 380)", removed)
	}
	if !has(t, main, "bazel/blob/m-oldest") || !has(t, main, "bazel/blob/m-old") {
		t.Fatal("a pr file was newer than main files but main files were evicted")
	}
	if has(t, pr, "bazel/blob/p-new") {
		t.Fatal("the older pr file survived")
	}
}

func TestEvictFirstFloodDoesNotTouchMain(t *testing.T) {
	root := t.TempDir()
	main, _ := NewDiskStore(filepath.Join(root, "main"))
	pr, _ := NewDiskStore(filepath.Join(root, "pr"), WithEvictFirst())
	j := NewJanitor(1000, nil, main, pr)
	putBytes(t, main, "bazel/blob/m1", 300, 48*time.Hour)
	putBytes(t, main, "bazel/blob/m2", 300, 47*time.Hour)
	for i := 0; i < 20; i++ {
		putBytes(t, pr, "bazel/blob/p"+string(rune('a'+i)), 100, 0)
		j.Sweep()
	}
	if !has(t, main, "bazel/blob/m1") || !has(t, main, "bazel/blob/m2") {
		t.Fatal("a stream of pr uploads evicted main entries")
	}
	if got := diskBytes(root); got > 1000 {
		t.Fatalf("cap exceeded: %d", got)
	}
}

func TestEvictFirstStillEvictsMainWhenPrIsEmpty(t *testing.T) {
	root := t.TempDir()
	main, _ := NewDiskStore(filepath.Join(root, "main"))
	pr, _ := NewDiskStore(filepath.Join(root, "pr"), WithEvictFirst())
	putBytes(t, main, "bazel/blob/old", 300, 3*time.Hour)
	putBytes(t, main, "bazel/blob/new", 300, time.Hour)
	if removed := NewJanitor(500, nil, main, pr).Sweep(); removed != 300 {
		t.Fatalf("removed %d, want 300", removed)
	}
	if has(t, main, "bazel/blob/old") || !has(t, main, "bazel/blob/new") {
		t.Fatal("main did not evict least recently used first")
	}
}

func TestEvictionKeepsEntryReplacedAfterScan(t *testing.T) {
	for _, tc := range []struct {
		name string
		hook func(j *Janitor, s *DiskStore, key string)
	}{
		{"before the rename", func(j *Janitor, s *DiskStore, key string) {
			j.beforeEvict = func(string) { _ = s.Replace(context.Background(), key, bytes.NewReader([]byte("new")), 3) }
		}},
		{"after the rename", func(j *Janitor, s *DiskStore, key string) {
			j.afterMove = func(string) { _ = s.Replace(context.Background(), key, bytes.NewReader([]byte("newer")), 5) }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := NewDiskStore(t.TempDir())
			putBytes(t, s, "bazel/action/k", 100, 5*time.Hour)
			j := NewJanitor(50, nil, s)
			tc.hook(j, s, "bazel/action/k")
			j.Sweep()
			rc, size, err := s.Get(context.Background(), "bazel/action/k")
			if err != nil {
				t.Fatalf("the replaced entry was evicted: %v", err)
			}
			rc.Close()
			if size != 3 && size != 5 {
				t.Fatalf("size %d: not the replacement", size)
			}
		})
	}
}

func TestEvictionMovedFileThatChangedIsRestored(t *testing.T) {
	s, _ := NewDiskStore(t.TempDir())
	putBytes(t, s, "bazel/action/k", 100, 5*time.Hour)
	_, p, _ := s.path("bazel/action/k")
	j := NewJanitor(50, nil, s)
	j.beforeEvict = func(string) {
		now := time.Now()
		_ = os.Chtimes(p, now, now)
	}
	if removed := j.Sweep(); removed != 0 {
		t.Fatalf("removed %d bytes of a file read after the scan", removed)
	}
	if !has(t, s, "bazel/action/k") {
		t.Fatal("entry lost")
	}
	entries, _ := os.ReadDir(filepath.Dir(p))
	if len(entries) != 1 {
		t.Fatalf("leftover files after a refused eviction: %d", len(entries))
	}
}

func TestReplaceCountsOnlyTheGrowth(t *testing.T) {
	s, _ := NewDiskStore(t.TempDir())
	j := NewJanitor(100, nil, s)
	for i := 0; i < 30; i++ {
		if err := s.Replace(context.Background(), "bazel/action/k", bytes.NewReader(bytes.Repeat([]byte("x"), 60)), 60); err != nil {
			t.Fatal(err)
		}
	}
	rel, ok := j.Reserve(40)
	if !ok {
		t.Fatal("30 replacements of one 60-byte entry were counted as 1800 bytes")
	}
	rel()
	if _, ok := j.Reserve(41); ok {
		t.Fatal("accounting too low: 60 bytes on disk plus 41 fits a 100-byte cap")
	}
}

func TestGuardedWritesEvictBeforeRefusing(t *testing.T) {
	root := t.TempDir()
	main, _ := NewDiskStore(filepath.Join(root, "main"))
	pr, _ := NewDiskStore(filepath.Join(root, "pr"), WithEvictFirst())
	j := NewJanitor(250, nil, main, pr)
	j.GuardWrites()
	blob := func(n int) *bytes.Reader { return bytes.NewReader(bytes.Repeat([]byte("x"), n)) }

	if err := main.Put(context.Background(), "bazel/blob/a", blob(100), 100); err != nil {
		t.Fatal(err)
	}
	if err := pr.Put(context.Background(), "bazel/blob/b", blob(100), 100); err != nil {
		t.Fatal(err)
	}
	if err := pr.Put(context.Background(), "bazel/blob/c", blob(100), 100); err != nil {
		t.Fatalf("a pr write evicts older pr entries: %v", err)
	}
	if has(t, pr, "bazel/blob/b") || !has(t, pr, "bazel/blob/c") || !has(t, main, "bazel/blob/a") {
		t.Fatal("expected b evicted for c, a kept")
	}
	if err := pr.Put(context.Background(), "bazel/blob/huge", blob(200), 200); !errors.Is(err, ErrFull) {
		t.Fatalf("pr write that does not fit next to main: got %v, want ErrFull", err)
	}
	if has(t, pr, "bazel/blob/huge") || !has(t, main, "bazel/blob/a") {
		t.Fatal("refused write left an entry or main lost one")
	}
	if got := diskBytes(root); got > 250 {
		t.Fatalf("cap exceeded: %d", got)
	}
}

func TestLowPriorityWriteNeverEvictsOtherStores(t *testing.T) {
	root := t.TempDir()
	main, _ := NewDiskStore(filepath.Join(root, "main"))
	pr, _ := NewDiskStore(filepath.Join(root, "pr"), WithEvictFirst())
	j := NewJanitor(1000, nil, main, pr)
	j.GuardWrites()
	blob := func(n int) *bytes.Reader { return bytes.NewReader(bytes.Repeat([]byte("x"), n)) }
	for _, k := range []string{"m1", "m2"} {
		if err := main.Put(context.Background(), "bazel/blob/"+k, blob(450), 450); err != nil {
			t.Fatal(err)
		}
	}
	if err := pr.Put(context.Background(), "bazel/blob/p1", blob(100), 100); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 5; i++ {
		err := pr.Put(context.Background(), "bazel/blob/big", blob(300), 300)
		if !errors.Is(err, ErrFull) {
			t.Fatalf("pr write of 300 next to 900 bytes of main: got %v", err)
		}
		if !has(t, main, "bazel/blob/m1") || !has(t, main, "bazel/blob/m2") {
			t.Fatal("a refused pr write evicted main entries")
		}
	}
	if err := pr.Put(context.Background(), "bazel/blob/p2", blob(100), 100); err != nil {
		t.Fatalf("a pr write that fits after evicting pr: %v", err)
	}
	if err := main.Put(context.Background(), "bazel/blob/m3", blob(300), 300); err != nil {
		t.Fatalf("a main write evicts to fit: %v", err)
	}
	if got := diskBytes(root); got > 1000 {
		t.Fatalf("cap exceeded: %d", got)
	}
	if has(t, pr, "bazel/blob/p2") {
		t.Fatal("pr entry survived a main write that needed its room")
	}
}
