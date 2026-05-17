package cache_test

import (
	"bytes"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"cache-nx/internal/auth"
	"cache-nx/internal/cache"
	"cache-nx/internal/store"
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
	if _, err := c.Put(auth.RoleCIMain, "m", bytes.NewReader([]byte("m")), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Put(auth.RoleCIPR, "p", bytes.NewReader([]byte("p")), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Put(auth.RoleDeveloper, "x", bytes.NewReader([]byte("x")), 1); !errors.Is(err, cache.ErrForbidden) {
		t.Fatalf("dev write: got %v, want ErrForbidden", err)
	}
}

func TestCacheGetFallbackForNonCIMain(t *testing.T) {
	c := newTestCache(t)
	if _, err := c.Put(auth.RoleCIPR, "only-in-pr", bytes.NewReader([]byte("v")), 1); err != nil {
		t.Fatal(err)
	}

	for _, role := range []auth.Role{auth.RoleCIPR, auth.RoleDeveloper} {
		res, err := c.Get(role, "only-in-pr")
		if err != nil {
			t.Fatalf("%s get: %v", role, err)
		}
		if res.Level != auth.LevelPR {
			t.Errorf("%s served from %s, want pr", role, res.Level)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if string(body) != "v" {
			t.Errorf("%s body: %q", role, body)
		}
	}

	_, err := c.Get(auth.RoleCIMain, "only-in-pr")
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ci-main fallback to pr should NOT happen; got %v", err)
	}
}

func TestCacheGetPrefersMain(t *testing.T) {
	c := newTestCache(t)
	if _, err := c.Put(auth.RoleCIMain, "h", bytes.NewReader([]byte("main")), 4); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Put(auth.RoleCIPR, "h", bytes.NewReader([]byte("prpr")), 4); err != nil {
		t.Fatal(err)
	}
	res, err := c.Get(auth.RoleDeveloper, "h")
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
	if _, err := c.Put(auth.RoleCIPR, "p", bytes.NewReader([]byte("v")), 1); err != nil {
		t.Fatal(err)
	}
	res, err := c.Has(auth.RoleDeveloper, "p")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Found || res.Level != auth.LevelPR {
		t.Errorf("dev HAS: %+v", res)
	}
	res, err = c.Has(auth.RoleCIMain, "p")
	if err != nil {
		t.Fatal(err)
	}
	if res.Found {
		t.Errorf("ci-main HAS should miss; got %+v", res)
	}
}
