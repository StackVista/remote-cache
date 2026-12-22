// Package store provides the Store interface and its disk and S3 implementations.
// A Store is a flat content-addressable namespace; the cache router composes
// two Stores (one per level) into the role-aware Cache.
package store

import (
	"context"
	"errors"
	"io"
)

var (
	ErrNotFound      = errors.New("cache entry not found")
	ErrAlreadyExists = errors.New("cache entry already exists")
	// ErrUnavailable is a transient backend failure the client should retry later.
	ErrUnavailable = errors.New("cache backend temporarily unavailable")
	// ErrFull means the write does not fit under the size cap; the entry is
	// refused, not retried by the client. It is not a backend failure.
	ErrFull = errors.New("cache is full")
)

// Store is a flat namespace of entries. Put creates an entry only if it is
// absent; Replace atomically overwrites (readers see the old or the new
// content, never a mix). Replace is part of the interface so that an
// implementation without it fails to build instead of failing requests.
type Store interface {
	Get(ctx context.Context, hash string) (io.ReadCloser, int64, error)
	Put(ctx context.Context, hash string, r io.Reader, size int64) error
	Replace(ctx context.Context, hash string, r io.Reader, size int64) error
	Has(ctx context.Context, hash string) (bool, error)
}

var (
	_ Store = (*DiskStore)(nil)
	_ Store = (*S3Store)(nil)
	_ Store = (*TieredStore)(nil)
)
