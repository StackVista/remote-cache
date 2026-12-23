package cache_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"remote-cache/internal/auth"
	"remote-cache/internal/cache"
	"remote-cache/internal/store"
)

func newTestCache(t *testing.T) *cache.Cache {
	t.Helper()
	root := t.TempDir()
	main, err := store.NewDiskStore(filepath.Join(root, "main"))
	if err != nil {
		t.Fatal(err)
	}
	pr, err := store.NewDiskStore(filepath.Join(root, "pr"))
	if err != nil {
		t.Fatal(err)
	}
	return cache.New(main, pr)
}

func TestCachePutLevelsByRole(t *testing.T) {
	c := newTestCache(t)
	if _, err := c.Put(context.Background(), auth.RoleCIMain, "m", bytes.NewReader([]byte("m")), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Put(context.Background(), auth.RoleCIPR, "p", bytes.NewReader([]byte("p")), 1); err != nil {
		t.Fatal(err)
	}
	for _, role := range []auth.Role{auth.RoleDeveloper, auth.RoleDeveloperPR} {
		if _, err := c.Put(context.Background(), role, "x", bytes.NewReader([]byte("x")), 1); !errors.Is(err, cache.ErrForbidden) {
			t.Fatalf("%s write: got %v, want ErrForbidden", role, err)
		}
	}
}

func TestCacheGetFallbackForNonCIMain(t *testing.T) {
	c := newTestCache(t)
	if _, err := c.Put(context.Background(), auth.RoleCIPR, "only-in-pr", bytes.NewReader([]byte("v")), 1); err != nil {
		t.Fatal(err)
	}

	res, err := c.Get(context.Background(), auth.RoleCIPR, "only-in-pr")
	if err != nil {
		t.Fatalf("ci-pr get: %v", err)
	}
	if res.Level != auth.LevelPR {
		t.Errorf("ci-pr served from %s, want pr", res.Level)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(body) != "v" {
		t.Errorf("ci-pr body: %q", body)
	}
	for _, role := range []auth.Role{auth.RoleDeveloper, auth.RoleCIMain, auth.RoleCIMainRead} {
		if _, err := c.Get(context.Background(), role, "only-in-pr"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s must not read the pr level: %v", role, err)
		}
	}
}

func TestCacheGetPrefersMain(t *testing.T) {
	c := newTestCache(t)
	if _, err := c.Put(context.Background(), auth.RoleCIMain, "h", bytes.NewReader([]byte("main")), 4); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Put(context.Background(), auth.RoleCIPR, "h", bytes.NewReader([]byte("prpr")), 4); err != nil {
		t.Fatal(err)
	}
	res, err := c.Get(context.Background(), auth.RoleDeveloper, "h")
	if err != nil {
		t.Fatal(err)
	}
	if res.Level != auth.LevelMain {
		t.Errorf("served from %s, want main", res.Level)
	}
	res.Body.Close()
}

func TestCacheHasFallback(t *testing.T) {
	c := newTestCache(t)
	if _, err := c.Put(context.Background(), auth.RoleCIPR, "p", bytes.NewReader([]byte("v")), 1); err != nil {
		t.Fatal(err)
	}
	res, err := c.Has(context.Background(), auth.RoleCIPR, "p")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Found || res.Level != auth.LevelPR {
		t.Errorf("ci-pr HAS: %+v", res)
	}
	if res, err = c.Has(context.Background(), auth.RoleDeveloper, "p"); err != nil || res.Found {
		t.Errorf("dev HAS must miss: %+v, %v", res, err)
	}
	res, err = c.Has(context.Background(), auth.RoleCIMain, "p")
	if err != nil {
		t.Fatal(err)
	}
	if res.Found {
		t.Errorf("ci-main HAS should miss; got %+v", res)
	}
}

func TestCacheReplaceStaysInWriteLevel(t *testing.T) {
	c := newTestCache(t)
	put := func(role auth.Role, body string) {
		t.Helper()
		if _, err := c.Replace(context.Background(), role, "k", bytes.NewReader([]byte(body)), int64(len(body))); err != nil {
			t.Fatal(err)
		}
	}
	read := func(role auth.Role) string {
		t.Helper()
		res, err := c.Get(context.Background(), role, "k")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	put(auth.RoleCIMain, "m1")
	put(auth.RoleCIPR, "p1")
	put(auth.RoleCIPR, "p2")
	if got := read(auth.RoleCIMain); got != "m1" {
		t.Fatalf("ci-pr replace reached main: %q", got)
	}
	put(auth.RoleCIMain, "m2")
	if got := read(auth.RoleCIPR); got != "m2" {
		t.Fatalf("got %q", got)
	}
	for _, role := range []auth.Role{auth.RoleDeveloper, auth.RoleDeveloperPR} {
		if _, err := c.Replace(context.Background(), role, "k", bytes.NewReader([]byte("x")), 1); !errors.Is(err, cache.ErrForbidden) {
			t.Fatalf("%s replace: %v", role, err)
		}
	}
}

func TestImmutableExcludesActionResults(t *testing.T) {
	for key, want := range map[string]bool{
		cache.NxKey("h"):                       true,
		cache.BazelKey(cache.BazelBlob, "h"):   true,
		cache.BazelKey(cache.BazelAction, "h"): false,
	} {
		if cache.Immutable(key) != want {
			t.Errorf("Immutable(%q) = %v", key, !want)
		}
	}
}
