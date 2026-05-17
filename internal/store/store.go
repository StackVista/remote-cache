// Package store provides the Store interface and its disk and S3 implementations.
// A Store is a flat content-addressable namespace; the cache router composes
// two Stores (one per level) into the role-aware Cache.
package store

import (
	"errors"
	"io"
)

var (
	ErrNotFound      = errors.New("cache entry not found")
	ErrAlreadyExists = errors.New("cache entry already exists")
)

type Store interface {
	Get(hash string) (io.ReadCloser, int64, error)
	Put(hash string, r io.Reader, size int64) error
	Has(hash string) (bool, error)
}
