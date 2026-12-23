package store_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"remote-cache/internal/store"
)

func newTestStore(t *testing.T) *store.DiskStore {
	t.Helper()
	s, err := store.NewDiskStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestDiskStoreRoundTrip(t *testing.T) {
	s := newTestStore(t)
	want := []byte("hello world payload")
	if err := s.Put(context.Background(), "abcdef", bytes.NewReader(want), int64(len(want))); err != nil {
		t.Fatalf("put: %v", err)
	}

	rc, size, err := s.Get(context.Background(), "abcdef")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer rc.Close()
	if size != int64(len(want)) {
		t.Errorf("size: got %d, want %d", size, len(want))
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("body: got %q, want %q", got, want)
	}
}

func TestDiskStoreNoOverwrite(t *testing.T) {
	s := newTestStore(t)
	if err := s.Put(context.Background(), "abcdef", strings.NewReader("first"), 5); err != nil {
		t.Fatalf("first put: %v", err)
	}
	err := s.Put(context.Background(), "abcdef", strings.NewReader("second"), 6)
	if !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("second put: got %v, want ErrAlreadyExists", err)
	}
}

func TestDiskStoreGetMissing(t *testing.T) {
	s := newTestStore(t)
	_, _, err := s.Get(context.Background(), "abcdef")
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("get missing: got %v, want ErrNotFound", err)
	}
}

func TestDiskStoreHas(t *testing.T) {
	s := newTestStore(t)
	exists, err := s.Has(context.Background(), "abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Error("expected missing")
	}
	if err := s.Put(context.Background(), "abcdef", strings.NewReader("x"), 1); err != nil {
		t.Fatal(err)
	}
	exists, err = s.Has(context.Background(), "abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if !exists {
		t.Error("expected present")
	}
}

func TestDiskStoreShortWrite(t *testing.T) {
	s := newTestStore(t)
	err := s.Put(context.Background(), "abcdef", strings.NewReader("ab"), 5)
	if err == nil {
		t.Fatal("expected short-write error, got nil")
	}
}

func TestDiskStoreNamespacedKeys(t *testing.T) {
	root := t.TempDir()
	s, err := store.NewDiskStore(root)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]string{"bazel/blob/abcdef": "blob", "bazel/action/abcdef": "ar", "nx/abcdef": "nx", "abcdef": "bare"}
	for key, body := range keys {
		if err := s.Put(context.Background(), key, strings.NewReader(body), int64(len(body))); err != nil {
			t.Fatalf("put %s: %v", key, err)
		}
	}
	for key, want := range keys {
		rc, _, err := s.Get(context.Background(), key)
		if err != nil {
			t.Fatalf("get %s: %v", key, err)
		}
		got, _ := io.ReadAll(rc)
		rc.Close()
		if string(got) != want {
			t.Errorf("%s: got %q, want %q", key, got, want)
		}
	}
	for _, p := range []string{"bazel/blob/ab/abcdef", "bazel/action/ab/abcdef", "nx/ab/abcdef", "ab/abcdef"} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(p))); err != nil {
			t.Errorf("expected layout %s: %v", p, err)
		}
	}
	if err := s.Put(context.Background(), "bazel/blob/abcdef", strings.NewReader("blob"), 4); !errors.Is(err, store.ErrAlreadyExists) {
		t.Errorf("re-put namespaced: got %v, want ErrAlreadyExists", err)
	}
}

func TestDiskStoreRejectsTraversal(t *testing.T) {
	s := newTestStore(t)
	for _, key := range []string{"../x", "nx/../../x", "nx/./x", "nx//x", "nx/", "/abc", "..", "", "a\\b", "nx/a\x00b"} {
		if err := s.Put(context.Background(), key, strings.NewReader("x"), 1); err == nil {
			t.Errorf("put %q: expected error", key)
		}
		if _, _, err := s.Get(context.Background(), key); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("get %q: got %v, want ErrNotFound", key, err)
		}
		if ok, err := s.Has(context.Background(), key); ok || err != nil {
			t.Errorf("has %q: got %v, %v", key, ok, err)
		}
	}
}

func TestDiskWriteSyncsAndPublishes(t *testing.T) {
	s, _ := store.NewDiskStore(t.TempDir())
	for _, replace := range []bool{false, true} {
		put := s.Put
		if replace {
			put = s.Replace
		}
		if err := put(context.Background(), "cas/aabb", strings.NewReader("data"), 4); err != nil && !(replace == false && errors.Is(err, store.ErrAlreadyExists)) {
			t.Fatal(err)
		}
	}
	if ok, _ := s.Has(context.Background(), "cas/aabb"); !ok {
		t.Fatal("not published")
	}
	if err := s.Put(context.Background(), "cas/ccdd", strings.NewReader("ab"), 4); err == nil {
		t.Fatal("short write accepted")
	}
}
