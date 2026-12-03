package main

import (
	"bytes"
	"io"
	"log/slog"
	"strings"
	"testing"

	"remote-cache/internal/auth"
	"remote-cache/internal/cache"
	"remote-cache/internal/settings"
)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestDiskBackendCapEvictsLeastRecentlyRead(t *testing.T) {
	c, janitor, err := buildCache(settings.Storage{Backend: "disk", DiskDir: t.TempDir(), DiskMaxBytes: 1000}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if janitor == nil {
		t.Fatal("expected a janitor for a capped disk backend")
	}
	payload := bytes.Repeat([]byte("x"), 400)
	keys := []string{"bazel/blob/a", "bazel/blob/b", "bazel/blob/c"}
	put := func(k string) error {
		_, err := c.Put(auth.RoleCIMain, k, bytes.NewReader(payload), int64(len(payload)))
		return err
	}
	for _, k := range keys[:2] {
		if err := put(k); err != nil {
			t.Fatal(err)
		}
	}
	if err := put(keys[2]); err != nil {
		t.Fatalf("a write over the cap evicts the least recently read entry: %v", err)
	}

	var present int
	for _, k := range keys {
		if res, err := c.Has(auth.RoleCIMain, k); err != nil {
			t.Fatal(err)
		} else if res.Found {
			present++
		}
	}
	if present != 2 {
		t.Fatalf("%d of 3 entries present, want 2 (800 bytes under a 1000 byte cap)", present)
	}
}

func TestDiskBackendWithoutCapKeepsEverything(t *testing.T) {
	c, janitor, err := buildCache(settings.Storage{Backend: "disk", DiskDir: t.TempDir()}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if janitor != nil {
		t.Fatal("no cap, no janitor")
	}
	if _, err := c.Put(auth.RoleCIMain, cache.BazelKey(cache.BazelBlob, "a"), strings.NewReader("hi"), 2); err != nil {
		t.Fatal(err)
	}
}

func TestDiskBackendWithTier(t *testing.T) {
	c, janitor, err := buildCache(settings.Storage{Backend: "disk", DiskDir: t.TempDir(), TierDir: t.TempDir(), TierMaxBytes: 1000}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if janitor == nil {
		t.Fatal("a disk tier has a janitor")
	}
	if _, err := c.Put(auth.RoleCIMain, cache.BazelKey(cache.BazelBlob, "a"), strings.NewReader("hi"), 2); err != nil {
		t.Fatal(err)
	}
}
