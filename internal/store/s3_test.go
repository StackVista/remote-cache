package store_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"remote-cache/internal/store"
	"remote-cache/internal/testutil/s3fake"
)

func TestS3PutIsConditionalReplaceIsNot(t *testing.T) {
	fake, client := s3fake.Start(t)
	s := store.NewS3Store(client, "bucket", "main/")

	if err := s.Put(context.Background(), "nx/k", strings.NewReader("one"), 3); err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := s.Put(context.Background(), "nx/k", strings.NewReader("two"), 3); !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("second put: got %v, want ErrAlreadyExists", err)
	}
	if err := s.Replace(context.Background(), "nx/k", strings.NewReader("three"), 5); err != nil {
		t.Fatalf("replace: %v", err)
	}

	puts := fake.Puts()
	if len(puts) != 3 {
		t.Fatalf("%d PUTs, want 3", len(puts))
	}
	if puts[0].IfNoneMatch != "*" || puts[1].IfNoneMatch != "*" {
		t.Errorf("Put must send If-None-Match: *, got %q and %q", puts[0].IfNoneMatch, puts[1].IfNoneMatch)
	}
	if puts[2].IfNoneMatch != "" {
		t.Errorf("Replace must be unconditional, sent If-None-Match %q", puts[2].IfNoneMatch)
	}
	if b, _ := fake.Object("bucket/main/nx/k"); string(b) != "three" {
		t.Errorf("stored %q after replace", b)
	}
}

func TestS3GetHasMissingAndRoundTrip(t *testing.T) {
	_, client := s3fake.Start(t)
	s := store.NewS3Store(client, "bucket", "pr")

	if _, _, err := s.Get(context.Background(), "bazel/blob/aa"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("get missing: %v", err)
	}
	if ok, err := s.Has(context.Background(), "bazel/blob/aa"); ok || err != nil {
		t.Fatalf("has missing: %v %v", ok, err)
	}
	data := bytes.Repeat([]byte("s3"), 5000)
	if err := s.Put(context.Background(), "bazel/blob/aa", io.MultiReader(bytes.NewReader(data)), int64(len(data))); err != nil {
		t.Fatalf("put streamed body: %v", err)
	}
	if ok, _ := s.Has(context.Background(), "bazel/blob/aa"); !ok {
		t.Fatal("has after put")
	}
	rc, size, err := s.Get(context.Background(), "bazel/blob/aa")
	if err != nil || size != int64(len(data)) {
		t.Fatalf("get: %v size %d", err, size)
	}
	defer rc.Close()
	if got, _ := io.ReadAll(rc); !bytes.Equal(got, data) {
		t.Fatal("body differs")
	}
}

func TestS3ConditionalConflictIsRetried(t *testing.T) {
	fake, client := s3fake.Start(t)
	s := store.NewS3Store(client, "bucket", "main/")
	fake.ConflictNext(2)
	if err := s.Put(context.Background(), "bazel/blob/k", strings.NewReader("data"), 4); err != nil {
		t.Fatalf("put after two conflicts: %v", err)
	}
	if b, _ := fake.Object("bucket/main/bazel/blob/k"); string(b) != "data" {
		t.Errorf("stored %q, want full body after retry", b)
	}
	if n := len(fake.Puts()); n != 3 {
		t.Errorf("%d PUTs, want 3", n)
	}
}

func TestS3PersistentConflictIsUnavailable(t *testing.T) {
	fake, client := s3fake.Start(t)
	s := store.NewS3Store(client, "bucket", "main/")
	fake.ConflictNext(10)
	err := s.Put(context.Background(), "bazel/blob/k", strings.NewReader("data"), 4)
	if !errors.Is(err, store.ErrUnavailable) || errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("got %v, want ErrUnavailable", err)
	}
	if _, ok := fake.Object("bucket/main/bazel/blob/k"); ok {
		t.Error("object stored despite conflicts")
	}
}

func TestS3ConflictWithUnreplayableBodyIsUnavailable(t *testing.T) {
	fake, client := s3fake.Start(t)
	s := store.NewS3Store(client, "bucket", "main/")
	fake.ConflictNext(1)
	err := s.Put(context.Background(), "nx/k", io.MultiReader(strings.NewReader("data")), 4)
	if !errors.Is(err, store.ErrUnavailable) {
		t.Fatalf("got %v, want ErrUnavailable", err)
	}
	if n := len(fake.Puts()); n != 1 {
		t.Errorf("%d PUTs, want 1 (no replay of a stream)", n)
	}
}
