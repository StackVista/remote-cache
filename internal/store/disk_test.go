package store_test

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"cache-nx/internal/store"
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
	if err := s.Put("abcdef", bytes.NewReader(want), int64(len(want))); err != nil {
		t.Fatalf("put: %v", err)
	}

	rc, size, err := s.Get("abcdef")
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
	if err := s.Put("abcdef", strings.NewReader("first"), 5); err != nil {
		t.Fatalf("first put: %v", err)
	}
	err := s.Put("abcdef", strings.NewReader("second"), 6)
	if !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("second put: got %v, want ErrAlreadyExists", err)
	}
}

func TestDiskStoreGetMissing(t *testing.T) {
	s := newTestStore(t)
	_, _, err := s.Get("abcdef")
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("get missing: got %v, want ErrNotFound", err)
	}
}

func TestDiskStoreHas(t *testing.T) {
	s := newTestStore(t)
	exists, err := s.Has("abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Error("expected missing")
	}
	if err := s.Put("abcdef", strings.NewReader("x"), 1); err != nil {
		t.Fatal(err)
	}
	exists, err = s.Has("abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if !exists {
		t.Error("expected present")
	}
}

func TestDiskStoreShortWrite(t *testing.T) {
	s := newTestStore(t)
	err := s.Put("abcdef", strings.NewReader("ab"), 5)
	if err == nil {
		t.Fatal("expected short-write error, got nil")
	}
}
