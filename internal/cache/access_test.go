package cache_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"remote-cache/internal/auth"
	"remote-cache/internal/cache"
	"remote-cache/internal/store"
)

type errStore struct {
	store.Store
	err error
}

func (s errStore) Put(context.Context, string, io.Reader, int64) error     { return s.err }
func (s errStore) Replace(context.Context, string, io.Reader, int64) error { return s.err }
func (s errStore) Has(context.Context, string) (bool, error)               { return false, s.err }
func (s errStore) Get(context.Context, string) (io.ReadCloser, int64, error) {
	return nil, 0, s.err
}

type recorded []string

func (r *recorded) Hit(role auth.Role, level auth.Level) {
	*r = append(*r, fmt.Sprintf("hit %s %s", role, level))
}
func (r *recorded) Miss(role auth.Role) { *r = append(*r, "miss "+string(role)) }
func (r *recorded) Write(role auth.Role, level auth.Level, o cache.Outcome) {
	*r = append(*r, fmt.Sprintf("write %s %s %s", role, level, o))
}

func TestAccessClassifiesWriteErrors(t *testing.T) {
	boom := errors.New("disk on fire")
	for _, tc := range []struct {
		err   error
		want  cache.Outcome
		cause bool
	}{
		{nil, cache.Stored, false},
		{store.ErrAlreadyExists, cache.Exists, false},
		{store.ErrFull, cache.Full, true},
		{fmt.Errorf("wrapped: %w", store.ErrUnavailable), cache.Busy, true},
		{boom, cache.Failed, true},
	} {
		var rec recorded
		s := errStore{err: tc.err}
		a := cache.New(s, s).For(&rec)
		o, err := a.Put(context.Background(), auth.RoleCIPR, "k", strings.NewReader("v"), 1)
		if o != tc.want || (err != nil) != tc.cause {
			t.Errorf("%v: got %s, %v", tc.err, o, err)
		}
		if want := fmt.Sprintf("write ci-pr pr %s", tc.want); len(rec) != 1 || rec[0] != want {
			t.Errorf("%v: recorded %q, want [%q]", tc.err, rec, want)
		}
	}
}

func TestAccessForbiddenWriteNeverReachesStore(t *testing.T) {
	var rec recorded
	s := errStore{err: errors.New("store must not be called")}
	a := cache.New(s, s).For(&rec)
	for _, write := range []func(context.Context, auth.Role, string, io.Reader, int64) (cache.Outcome, error){a.Put, a.Replace} {
		if o, err := write(context.Background(), auth.RoleDeveloperPR, "k", strings.NewReader("v"), 1); o != cache.Forbidden || err != nil {
			t.Fatalf("got %s, %v", o, err)
		}
	}
	if len(rec) != 2 || rec[0] != "write developer-pr  forbidden" {
		t.Fatalf("recorded %q", rec)
	}
}

func TestAccessReadsRecordLevelOrMiss(t *testing.T) {
	c := newTestCache(t)
	var rec recorded
	a := c.For(&rec)
	if _, err := a.Put(context.Background(), auth.RoleCIPR, "k", strings.NewReader("v"), 1); err != nil {
		t.Fatal(err)
	}
	if res, o, _ := a.Get(context.Background(), auth.RoleCIPR, "k"); o != cache.Hit {
		t.Fatalf("get: %s", o)
	} else {
		res.Body.Close()
	}
	if _, o, _ := a.Get(context.Background(), auth.RoleCIMain, "k"); o != cache.Miss {
		t.Fatalf("ci-main reads pr: %s", o)
	}
	if o, _ := a.Has(context.Background(), auth.RoleDeveloperPR, "k"); o != cache.Hit {
		t.Fatalf("has: %s", o)
	}
	want := []string{"write ci-pr pr ok", "hit ci-pr pr", "miss ci-main", "hit developer-pr pr"}
	if fmt.Sprint(rec) != fmt.Sprint(want) {
		t.Fatalf("recorded %q, want %q", rec, want)
	}
}

func TestAccessReadFailureIsNotAMiss(t *testing.T) {
	var rec recorded
	s := errStore{err: errors.New("io")}
	a := cache.New(s, s).For(&rec)
	if _, o, err := a.Get(context.Background(), auth.RoleCIMain, "k"); o != cache.Failed || err == nil {
		t.Fatalf("get: %s %v", o, err)
	}
	if o, err := a.Has(context.Background(), auth.RoleCIMain, "k"); o != cache.Failed || err == nil {
		t.Fatalf("has: %s %v", o, err)
	}
	if len(rec) != 0 {
		t.Fatalf("failures recorded as reads: %q", rec)
	}
}
