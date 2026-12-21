package store

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func internalDisk(t *testing.T, root string) *DiskStore {
	t.Helper()
	d, err := NewDiskStore(root)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func internalRead(t *testing.T, s Store, key string) string {
	t.Helper()
	r, _, err := s.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func diskBytes(root string) (total int64) {
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, e := d.Info(); e == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

func TestSweepKeepsCommitsMadeWhileScanning(t *testing.T) {
	root := t.TempDir()
	a := internalDisk(t, filepath.Join(root, "a"))
	b := internalDisk(t, filepath.Join(root, "b"))
	back := internalDisk(t, filepath.Join(root, "back"))
	j := NewJanitor(1000, nil, a, b)
	tier := NewTieredStore(a, back, WithReserver(j), WithMaxObjectBytes(100))

	j.afterRoot = func(i int) {
		if i != 0 {
			return
		}
		for n := 0; n < 8; n++ {
			if err := tier.Put(context.Background(), fmt.Sprintf("nx/first%d", n), bytes.NewReader(make([]byte, 100)), 100); err != nil {
				t.Error(err)
			}
		}
	}
	j.Sweep()
	j.afterRoot = nil
	if got := j.known; got < 800 {
		t.Fatalf("sweep forgot 800 committed bytes: known=%d", got)
	}
	for n := 0; n < 8; n++ {
		if err := tier.Put(context.Background(), fmt.Sprintf("nx/second%d", n), bytes.NewReader(make([]byte, 100)), 100); err != nil {
			t.Fatal(err)
		}
	}
	if total := diskBytes(a.root); total > 1000 {
		t.Fatalf("committed disk use %d exceeds the 1000 byte cap", total)
	}
}

func TestOldFillCannotPublishAfterReupload(t *testing.T) {
	root := t.TempDir()
	fast := internalDisk(t, filepath.Join(root, "fast"))
	back := internalDisk(t, filepath.Join(root, "back"))
	tier := NewTieredStore(fast, back, WithReserver(NewJanitor(1000, nil, fast)))
	key := "nx/aaaaaaaa"
	if err := back.Put(context.Background(), key, strings.NewReader("old"), 3); err != nil {
		t.Fatal(err)
	}
	old, _, err := tier.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(old, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if err := back.Remove(key); err != nil {
		t.Fatal(err)
	}
	if err := tier.Put(context.Background(), key, io.MultiReader(strings.NewReader("new")), 3); err != nil {
		t.Fatal(err)
	}
	rest, _ := io.ReadAll(old)
	old.Close()
	if string(rest) != "ld" {
		t.Fatalf("the cancelled fill must not disturb the reader: %q", rest)
	}
	if got, want := internalRead(t, tier, key), internalRead(t, back, key); got != want {
		t.Fatalf("tier serves %q, backing holds %q", got, want)
	}
}

func TestFillStartedBeforeInvalidationIsRefused(t *testing.T) {
	root := t.TempDir()
	fast := internalDisk(t, filepath.Join(root, "fast"))
	back := internalDisk(t, filepath.Join(root, "back"))
	tier := NewTieredStore(fast, back)
	key := "nx/bbbbbbbb"
	gen := tier.gen(key).Load()
	tier.invalidate(key)
	if _, ok := tier.admit(key, 3, gen); ok {
		t.Fatal("a fill that read the backing store before an invalidation was admitted")
	}
}

func TestReservationsReleaseOnFillFailure(t *testing.T) {
	root := t.TempDir()
	fast := internalDisk(t, filepath.Join(root, "fast"))
	back := internalDisk(t, filepath.Join(root, "back"))
	j := NewJanitor(100, nil, fast)
	tier := NewTieredStore(fast, back, WithReserver(j))
	_ = back.Put(context.Background(), "nx/key", strings.NewReader("data"), 4)
	_ = os.RemoveAll(fast.root)
	_ = os.WriteFile(fast.root, []byte("file"), 0o600)

	r, _, err := tier.Get(context.Background(), "nx/key")
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(r)
	r.Close()
	if err != nil || string(b) != "data" {
		t.Fatalf("%q %v", b, err)
	}
	if j.reserved != 0 || len(tier.inflight) != 0 {
		t.Fatal("leaked reservation or in-flight key")
	}
}

func TestStartupCleanTempRestoresCap(t *testing.T) {
	root := t.TempDir()
	fast := internalDisk(t, filepath.Join(root, "fast"))
	back := internalDisk(t, filepath.Join(root, "back"))
	if err := os.WriteFile(filepath.Join(fast.root, ".tmp-crashed"), make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	if n := fast.CleanTemp(); n != 1 {
		t.Fatalf("removed %d staging files", n)
	}
	j := NewJanitor(1000, nil, fast)
	j.Sweep()
	tier := NewTieredStore(fast, back, WithReserver(j), WithMaxObjectBytes(100))
	for n := 0; n < 12; n++ {
		if err := tier.Put(context.Background(), fmt.Sprintf("nx/after%d", n), bytes.NewReader(make([]byte, 100)), 100); err != nil {
			t.Fatal(err)
		}
	}
	if total := diskBytes(fast.root); total > 1000 {
		t.Fatalf("disk use %d exceeds the cap", total)
	}
}

func TestCleanTempLeavesPublishedFiles(t *testing.T) {
	d := internalDisk(t, t.TempDir())
	_ = d.Put(context.Background(), "nx/keep", strings.NewReader("x"), 1)
	dir, _, _ := d.path("nx/zzzz")
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".tmp-x"), []byte("t"), 0o600)
	if n := d.CleanTemp(); n != 1 {
		t.Fatalf("removed %d", n)
	}
	if ok, _ := d.Has(context.Background(), "nx/keep"); !ok {
		t.Fatal("published file removed")
	}
}

func TestDiskWriteCountedWhenDirSyncFailsAfterPublish(t *testing.T) {
	old := syncDirFn
	syncDirFn = func(string) error { return fmt.Errorf("sync failed") }
	defer func() { syncDirFn = old }()

	d := internalDisk(t, t.TempDir())
	var counted int64
	fn := func(n int64) { counted += n }
	d.onWrite.Store(&fn)
	if err := d.Put(context.Background(), "abcdef", strings.NewReader("data"), 4); err != nil {
		t.Fatalf("put: %v", err)
	}
	if counted != 4 {
		t.Fatalf("counted %d, want 4", counted)
	}
	if got := internalRead(t, d, "abcdef"); got != "data" {
		t.Fatalf("got %q", got)
	}
}
