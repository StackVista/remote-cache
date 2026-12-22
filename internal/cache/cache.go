// Package cache routes reads and writes across the per-level stores based on
// the caller's role.
package cache

import (
	"context"
	"errors"
	"fmt"
	"io"

	"remote-cache/internal/auth"
	"remote-cache/internal/store"
)

// ErrForbidden is returned when the role is not permitted to perform the
// requested write. The HTTP layer maps this to 403.
var ErrForbidden = errors.New("write forbidden for role")

// Cache routes reads and writes across the per-level stores based on role.
type Cache struct {
	stores map[auth.Level]store.Store
}

func New(main, pr store.Store) *Cache {
	return &Cache{stores: map[auth.Level]store.Store{
		auth.LevelMain: main,
		auth.LevelPR:   pr,
	}}
}

// GetResult is what Get returns: the body, its size, and which level served it.
type GetResult struct {
	Body  io.ReadCloser
	Size  int64
	Level auth.Level
}

// Get walks the role's read levels in fallback order. Returns store.ErrNotFound
// when no level has the entry.
func (c *Cache) Get(ctx context.Context, role auth.Role, hash string) (*GetResult, error) {
	for _, lvl := range role.ReadLevels() {
		rc, size, err := c.stores[lvl].Get(ctx, hash)
		if err == nil {
			return &GetResult{Body: rc, Size: size, Level: lvl}, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("get from %s: %w", lvl, err)
		}
	}
	return nil, store.ErrNotFound
}

// HasResult mirrors GetResult for HEAD requests.
type HasResult struct {
	Found bool
	Level auth.Level
}

func (c *Cache) Has(ctx context.Context, role auth.Role, hash string) (HasResult, error) {
	for _, lvl := range role.ReadLevels() {
		ok, err := c.stores[lvl].Has(ctx, hash)
		if err != nil {
			return HasResult{}, fmt.Errorf("has on %s: %w", lvl, err)
		}
		if ok {
			return HasResult{Found: true, Level: lvl}, nil
		}
	}
	return HasResult{}, nil
}

// Put writes to the level the role owns. Returns ErrForbidden if the role
// cannot write, store.ErrAlreadyExists on duplicate hash.
func (c *Cache) Put(ctx context.Context, role auth.Role, hash string, r io.Reader, size int64) (auth.Level, error) {
	if !role.CanWrite() {
		return "", ErrForbidden
	}
	lvl := role.WriteLevel()
	if err := c.stores[lvl].Put(ctx, hash, r, size); err != nil {
		return lvl, err
	}
	return lvl, nil
}

// Replace overwrites the entry in the level the role owns, atomically. It is
// for entries whose key does not identify their content (Bazel action
// results); a role can only replace within its own write level.
func (c *Cache) Replace(ctx context.Context, role auth.Role, hash string, r io.Reader, size int64) (auth.Level, error) {
	if !role.CanWrite() {
		return "", ErrForbidden
	}
	lvl := role.WriteLevel()
	return lvl, c.stores[lvl].Replace(ctx, hash, r, size)
}
