// Package upload stages request bodies on local disk under a byte budget and
// deadlines, hashing them on the way, so a handler can verify a body before
// storing it.
package upload

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"remote-cache/internal/cache"
)

// Limits bound concurrent uploads. Every field must be positive.
type Limits struct {
	// MaxSpoolBytes caps bytes staged by all uploads together; each reserves
	// its Content-Length, or the route's body limit when the length is unknown.
	MaxSpoolBytes int64
	// MaxSpoolBytesPerUser caps one user's share, so one credential cannot hold
	// the whole budget.
	MaxSpoolBytesPerUser int64
	// IdleTimeout ends an upload that sends nothing for this long.
	IdleTimeout time.Duration
	// MaxDuration ends an upload whose body takes longer than this in total.
	MaxDuration time.Duration
}

// Outcomes of a refused upload, beyond those of the cache.
const (
	TooLarge   cache.Outcome = "too_large"
	Overloaded cache.Outcome = "overloaded"
	Timeout    cache.Outcome = "timeout"
	BadBody    cache.Outcome = "bad_body"
)

// Stager stages uploads into one spool directory.
type Stager struct {
	dir    string
	limits Limits
	budget *budget
}

// NewStager stages into dir; empty means os.TempDir.
func NewStager(dir string, l Limits) *Stager {
	return &Stager{dir: dir, limits: l, budget: &budget{max: l.MaxSpoolBytes, perUserMax: l.MaxSpoolBytesPerUser, perUser: map[string]int64{}}}
}

// PrepareDir returns a private spool directory under base (os.TempDir when
// empty), emptied of files a previous process left behind.
func PrepareDir(base string) (string, error) {
	if base == "" {
		base = os.TempDir()
	}
	dir := filepath.Join(base, "remote-cache-spool")
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// Staged is a fully received body, rewound. Close removes it.
type Staged struct {
	File   *os.File
	Size   int64
	SHA256 string

	release func()
	once    sync.Once
}

func (s *Staged) Close() {
	s.once.Do(func() {
		name := s.File.Name()
		s.File.Close()
		_ = os.Remove(name)
		if s.release != nil {
			s.release()
		}
	})
}

// Rejection is a body that could not be staged.
type Rejection struct {
	Status  int
	Message string
	Outcome cache.Outcome
	// Err is set for failures worth logging: a broken client body (4xx) or
	// the server's own (5xx).
	Err error
	// Close is set when the rest of the body was not read, so the connection
	// cannot be reused.
	Close bool
}

// Respond writes the rejection to w.
func (rj *Rejection) Respond(w http.ResponseWriter) {
	if rj.Close {
		w.Header().Set("Connection", "close")
	}
	if rj.Outcome == Overloaded {
		w.Header().Set("Retry-After", "5")
	}
	http.Error(w, rj.Message, rj.Status)
}

// Stage receives r's body, at most limit bytes, under the user's share of
// the budget. Exactly one of the results is non-nil.
func (s *Stager) Stage(w http.ResponseWriter, r *http.Request, user string, limit int64) (*Staged, *Rejection) {
	if r.ContentLength > limit {
		return nil, tooLarge()
	}
	need := r.ContentLength
	if need < 0 {
		need = limit
	}
	release, ok := s.budget.reserve(user, need)
	if !ok {
		return nil, &Rejection{Status: http.StatusServiceUnavailable, Message: "too many uploads in flight", Outcome: Overloaded, Close: true}
	}

	staged, err := s.spool(w, r, limit)
	if err == nil {
		staged.release = release
		return staged, nil
	}
	release()
	var big *http.MaxBytesError
	var bad *bodyError
	switch {
	case errors.As(err, &big):
		return nil, tooLarge()
	case errors.Is(err, os.ErrDeadlineExceeded):
		return nil, &Rejection{Status: http.StatusRequestTimeout, Message: "upload stalled", Outcome: Timeout, Close: true}
	case errors.As(err, &bad):
		return nil, &Rejection{Status: http.StatusBadRequest, Message: "could not read request body", Outcome: BadBody, Err: err, Close: true}
	}
	return nil, &Rejection{Status: http.StatusInternalServerError, Message: "internal error", Outcome: cache.Failed, Err: err}
}

// Drain reads and discards up to limit bytes of the body under the upload
// deadlines. Replying before the client finished sending makes it see a reset
// connection instead of the response.
func (s *Stager) Drain(w http.ResponseWriter, r *http.Request, limit int64) {
	rc := http.NewResponseController(w)
	_, _ = io.Copy(io.Discard, io.LimitReader(s.idleReader(rc, r.Body), limit))
	_ = rc.SetReadDeadline(time.Time{})
}

func tooLarge() *Rejection {
	return &Rejection{Status: http.StatusRequestEntityTooLarge, Message: "body too large", Outcome: TooLarge, Close: true}
}

// spool copies the body to a temp file, hashing as it goes, and rewinds it.
// Errors of the body are *bodyError; any other error is the server's.
func (s *Stager) spool(w http.ResponseWriter, r *http.Request, limit int64) (*Staged, error) {
	f, err := os.CreateTemp(s.dir, "bazel-put-*")
	if err != nil {
		return nil, err
	}
	st := &Staged{File: f}
	rc := http.NewResponseController(w)
	h := sha256.New()
	src := bodyReader{http.MaxBytesReader(w, io.NopCloser(s.idleReader(rc, r.Body)), limit)}
	n, err := io.Copy(io.MultiWriter(f, h), src)
	_ = rc.SetReadDeadline(time.Time{})
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		st.Close()
		return nil, err
	}
	st.Size = n
	st.SHA256 = hex.EncodeToString(h.Sum(nil))
	return st, nil
}

type budget struct {
	mu         sync.Mutex
	used       int64
	max        int64
	perUserMax int64
	perUser    map[string]int64
}

func (b *budget) reserve(user string, n int64) (release func(), ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used+n > b.max || b.perUser[user]+n > b.perUserMax {
		return nil, false
	}
	b.used += n
	b.perUser[user] += n
	return func() {
		b.mu.Lock()
		b.used -= n
		if b.perUser[user] -= n; b.perUser[user] == 0 {
			delete(b.perUser, user)
		}
		b.mu.Unlock()
	}, true
}

// idleReader moves the connection's read deadline forward before every read,
// never past the upload's overall deadline.
type idleReader struct {
	rc       *http.ResponseController
	idle     time.Duration
	deadline time.Time
	r        io.Reader
}

func (s *Stager) idleReader(rc *http.ResponseController, r io.Reader) *idleReader {
	return &idleReader{rc: rc, idle: s.limits.IdleTimeout, deadline: time.Now().Add(s.limits.MaxDuration), r: r}
}

func (i *idleReader) Read(p []byte) (int, error) {
	now := time.Now()
	if !now.Before(i.deadline) {
		return 0, os.ErrDeadlineExceeded
	}
	next := now.Add(i.idle)
	if next.After(i.deadline) {
		next = i.deadline
	}
	_ = i.rc.SetReadDeadline(next)
	return i.r.Read(p)
}

// bodyError marks a failure of the client's request body, as opposed to the
// server's own storage.
type bodyError struct{ err error }

func (e *bodyError) Error() string { return e.err.Error() }
func (e *bodyError) Unwrap() error { return e.err }

type bodyReader struct{ r io.Reader }

func (b bodyReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && err != io.EOF {
		err = &bodyError{err}
	}
	return n, err
}
