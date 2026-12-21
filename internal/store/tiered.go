package store

import (
	"context"
	"errors"
	"hash/fnv"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
)

// Reserver hands out disk capacity for fills that are about to start.
type Reserver interface {
	Reserve(n int64) (release func(), ok bool)
}

// TieredStore reads through a fast Store (disk) in front of a durable backing
// Store (S3). The backing store is the source of truth: a write succeeds only
// once the backing store has it, existence checks ask it, and the fast tier may
// lose any entry. Only immutable content belongs in the fast tier, see
// WithCacheable.
type TieredStore struct {
	fast, backing Store
	maxObject     int64
	log           *slog.Logger
	reserver      Reserver
	cacheable     func(key string) bool

	mu       sync.Mutex
	inflight map[string]*fillReader
	gens     [genStripes]atomic.Uint64
}

const genStripes = 256

// gen is the invalidation generation of the stripe key falls in. A fill that
// started from backing content read before an invalidation must not publish.
func (t *TieredStore) gen(key string) *atomic.Uint64 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return &t.gens[h.Sum32()%genStripes]
}

type TieredOption func(*TieredStore)

// WithMaxObjectBytes keeps objects larger than n out of the fast tier.
func WithMaxObjectBytes(n int64) TieredOption {
	return func(t *TieredStore) { t.maxObject = n }
}

func WithLogger(l *slog.Logger) TieredOption {
	return func(t *TieredStore) { t.log = l }
}

// WithReserver makes every fill claim capacity first; without capacity the
// object is served from the backing store only.
func WithReserver(r Reserver) TieredOption {
	return func(t *TieredStore) { t.reserver = r }
}

// WithCacheable restricts the fast tier to keys for which f is true. Other
// keys go straight to the backing store and are never kept on disk.
func WithCacheable(f func(key string) bool) TieredOption {
	return func(t *TieredStore) { t.cacheable = f }
}

func NewTieredStore(fast, backing Store, opts ...TieredOption) *TieredStore {
	t := &TieredStore{fast: fast, backing: backing, inflight: map[string]*fillReader{}}
	for _, o := range opts {
		o(t)
	}
	return t
}

func (t *TieredStore) eligible(key string, size int64) bool {
	if t.cacheable != nil && !t.cacheable(key) {
		return false
	}
	return size >= 0 && (t.maxObject <= 0 || size <= t.maxObject)
}

func (t *TieredStore) warn(msg, key string, err error) {
	if t.log != nil {
		t.log.Warn(msg, "key", key, "err", err)
	}
}

// admit claims the right to fill key: one fill per key at a time, only with
// reserved capacity, and only if the key was not invalidated since gen was read.
// register must be called with the fill once it exists; release when it ends.
func (t *TieredStore) admit(key string, size int64, gen uint64) (release func(), ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, busy := t.inflight[key]; busy || t.gen(key).Load() != gen {
		return nil, false
	}
	free := func() {}
	if t.reserver != nil {
		r, ok := t.reserver.Reserve(size)
		if !ok {
			return nil, false
		}
		free = r
	}
	t.inflight[key] = nil
	return func() {
		free()
		t.mu.Lock()
		delete(t.inflight, key)
		t.mu.Unlock()
	}, true
}

// Get serves from the fast tier. On a miss it streams from the backing store
// and, when admitted, fills the fast tier as the caller reads; the fast entry
// appears only once the whole object was read.
func (t *TieredStore) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if t.cacheable != nil && !t.cacheable(key) {
		return t.backing.Get(ctx, key)
	}
	if rc, size, err := t.fast.Get(ctx, key); err == nil {
		return rc, size, nil
	} else if !errors.Is(err, ErrNotFound) {
		t.warn("fast tier get failed", key, err)
	}
	gen := t.gen(key).Load()
	rc, size, err := t.backing.Get(ctx, key)
	if err != nil {
		return nil, 0, err
	}
	if !t.eligible(key, size) {
		return rc, size, nil
	}
	release, ok := t.admit(key, size, gen)
	if !ok {
		return rc, size, nil
	}
	return t.fill(ctx, key, rc, size, release, gen), size, nil
}

// Has asks the backing store: a fast-tier copy must not vouch for an object the
// backing store lacks, because callers skip uploads when it exists.
func (t *TieredStore) Has(ctx context.Context, key string) (bool, error) {
	return t.backing.Has(ctx, key)
}

// Put writes the backing store first. The fast tier is then refreshed when r
// can be rewound; otherwise any stale fast copy is dropped and the entry fills
// on first read. Fills of the previous content are cancelled first, so none of
// them can publish after the new content was acknowledged. A failed backing
// write also drops the fast copy, as it may have committed before failing.
func (t *TieredStore) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	err := t.backing.Put(ctx, key, r, size)
	if t.cacheable != nil && !t.cacheable(key) {
		return err
	}
	if err != nil {
		if !errors.Is(err, ErrAlreadyExists) {
			t.invalidate(key)
		}
		return err
	}
	t.invalidate(key)
	rs, ok := r.(io.ReadSeeker)
	if !ok || !t.eligible(key, size) {
		return nil
	}
	release, admitted := t.admit(key, size, t.gen(key).Load())
	if !admitted {
		t.invalidate(key)
		return nil
	}
	defer release()
	if _, err := rs.Seek(0, io.SeekStart); err != nil {
		return nil
	}
	if err := t.fast.Replace(ctx, key, rs, size); err != nil {
		t.warn("fast tier put failed", key, err)
	}
	return nil
}

// Replace overwrites in the backing store and drops the fast copy, also on
// failure as the write may have committed.
func (t *TieredStore) Replace(ctx context.Context, key string, r io.Reader, size int64) error {
	err := t.backing.Replace(ctx, key, r, size)
	t.invalidate(key)
	return err
}

// invalidate drops the fast copy of key. Fills of older content are cancelled
// and awaited, so none can publish afterwards, and fills that read the backing
// store before this call are refused by the generation check.
func (t *TieredStore) invalidate(key string) {
	t.gen(key).Add(1)
	t.mu.Lock()
	f := t.inflight[key]
	t.mu.Unlock()
	if f != nil {
		f.cancel()
	}
	if rm, ok := t.fast.(interface{ Remove(string) error }); ok {
		if err := rm.Remove(key); err != nil {
			t.warn("fast tier invalidate failed", key, err)
		}
	}
}

func (t *TieredStore) fill(ctx context.Context, key string, src io.ReadCloser, size int64, release func(), gen uint64) io.ReadCloser {
	pr, pw := io.Pipe()
	f := &fillReader{src: src, pw: pw, size: size, done: make(chan struct{})}
	t.mu.Lock()
	t.inflight[key] = f
	t.mu.Unlock()
	// The fill ends when its pipe closes, not when the request context does.
	ctx = context.WithoutCancel(ctx)
	go func() {
		err := t.fast.Put(ctx, key, pr, size)
		if err != nil && !errors.Is(err, ErrAlreadyExists) {
			t.warn("fast tier fill failed", key, err)
		}
		pr.CloseWithError(errFillStopped)
		release()
		close(f.done)
	}()
	if t.gen(key).Load() != gen {
		f.cancel()
	}
	return f
}

var (
	errFillStopped   = errors.New("fast tier fill stopped")
	errFillCancelled = errors.New("fast tier fill cancelled")
)

// fillReader copies what the caller reads into the fast tier. Once the fast
// tier stops accepting data (error, or entry already present), the caller
// keeps reading undisturbed.
type fillReader struct {
	src  io.ReadCloser
	pw   *io.PipeWriter
	size int64
	done chan struct{}

	mu     sync.Mutex
	read   int64
	failed bool
	closed bool
}

func (f *fillReader) Read(p []byte) (int, error) {
	n, err := f.src.Read(p)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.read += int64(n)
	if n > 0 && !f.failed {
		if _, werr := f.pw.Write(p[:n]); werr != nil {
			f.failed = true
		}
	}
	if err != nil {
		f.finish(err)
	}
	return n, err
}

func (f *fillReader) Close() error {
	f.mu.Lock()
	if f.read == f.size {
		f.finish(io.EOF)
	} else {
		f.finish(io.ErrUnexpectedEOF)
	}
	f.mu.Unlock()
	return f.src.Close()
}

// cancel aborts the fill and waits until it can no longer publish.
func (f *fillReader) cancel() {
	f.pw.CloseWithError(errFillCancelled)
	<-f.done
}

func (f *fillReader) finish(cause error) {
	if f.closed {
		return
	}
	f.closed = true
	if cause == io.EOF {
		f.pw.Close()
	} else {
		f.pw.CloseWithError(cause)
	}
	<-f.done
}
