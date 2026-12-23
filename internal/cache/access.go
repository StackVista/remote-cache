package cache

import (
	"context"
	"errors"
	"io"

	"remote-cache/internal/auth"
	"remote-cache/internal/store"
)

// Outcome classifies a cache operation. Its value is the result label of the
// write metrics.
type Outcome string

const (
	Hit       Outcome = "hit"
	Miss      Outcome = "miss"
	Stored    Outcome = "ok"
	Exists    Outcome = "exists"
	Forbidden Outcome = "forbidden"
	Full      Outcome = "full"
	Busy      Outcome = "unavailable"
	Failed    Outcome = "error"
)

// Recorder receives every outcome Access produces, for one protocol.
type Recorder interface {
	Hit(role auth.Role, level auth.Level)
	Miss(role auth.Role)
	Write(role auth.Role, level auth.Level, o Outcome)
}

// Access is the Cache as one protocol sees it: store errors become Outcomes
// and each one is recorded. The error returned alongside Failed or Busy is
// the cause, for logging.
type Access struct {
	cache *Cache
	rec   Recorder
}

func (c *Cache) For(rec Recorder) *Access { return &Access{cache: c, rec: rec} }

// Get returns the entry on Hit; the caller closes its Body.
func (a *Access) Get(ctx context.Context, role auth.Role, key string) (*GetResult, Outcome, error) {
	res, err := a.cache.Get(ctx, role, key)
	switch {
	case err == nil:
		a.rec.Hit(role, res.Level)
		return res, Hit, nil
	case errors.Is(err, store.ErrNotFound):
		a.rec.Miss(role)
		return nil, Miss, nil
	case errors.Is(err, store.ErrUnavailable):
		return nil, Busy, err
	}
	return nil, Failed, err
}

func (a *Access) Has(ctx context.Context, role auth.Role, key string) (Outcome, error) {
	res, err := a.cache.Has(ctx, role, key)
	switch {
	case errors.Is(err, store.ErrUnavailable):
		return Busy, err
	case err != nil:
		return Failed, err
	case res.Found:
		a.rec.Hit(role, res.Level)
		return Hit, nil
	}
	a.rec.Miss(role)
	return Miss, nil
}

// Put creates the entry in the role's write level; an existing entry is Exists.
func (a *Access) Put(ctx context.Context, role auth.Role, key string, r io.Reader, size int64) (Outcome, error) {
	lvl, err := a.cache.Put(ctx, role, key, r, size)
	return a.wrote(role, lvl, err)
}

// Replace overwrites the entry in the role's write level.
func (a *Access) Replace(ctx context.Context, role auth.Role, key string, r io.Reader, size int64) (Outcome, error) {
	lvl, err := a.cache.Replace(ctx, role, key, r, size)
	return a.wrote(role, lvl, err)
}

// Refuse records a write the protocol turned down before it reached the cache.
func (a *Access) Refuse(role auth.Role, o Outcome) {
	a.rec.Write(role, role.WriteLevel(), o)
}

func (a *Access) wrote(role auth.Role, lvl auth.Level, err error) (Outcome, error) {
	o, cause := classify(err)
	a.rec.Write(role, lvl, o)
	return o, cause
}

func classify(err error) (Outcome, error) {
	switch {
	case err == nil:
		return Stored, nil
	case errors.Is(err, ErrForbidden):
		return Forbidden, nil
	case errors.Is(err, store.ErrAlreadyExists):
		return Exists, nil
	case errors.Is(err, store.ErrFull):
		return Full, err
	case errors.Is(err, store.ErrUnavailable):
		return Busy, err
	}
	return Failed, err
}
