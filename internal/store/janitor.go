package store

import (
	"context"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// evictTarget is the fraction of the cap eviction shrinks to, so a cache at
// the cap is not rescanned on every write.
const evictTarget = 0.9

const staleTmpAge = time.Hour

// Janitor keeps the combined size of several DiskStores under a byte cap by
// deleting the least recently read files, files of WithEvictFirst stores before
// all others. Readers holding an open file are unaffected by its removal.
type Janitor struct {
	stores []*DiskStore
	max    int64
	log    *slog.Logger
	kick   chan struct{}

	afterRoot func(i int)
	// beforeEvict and afterMove let tests land a write at the two points where
	// an eviction can race one.
	beforeEvict func(path string)
	afterMove   func(path string)

	sweepMu sync.Mutex

	mu        sync.Mutex
	known     int64
	reserved  int64
	wanted    int64
	wantedLow int64
	sweeping  bool
	delta     int64
}

func NewJanitor(maxBytes int64, log *slog.Logger, stores ...*DiskStore) *Janitor {
	j := &Janitor{stores: stores, max: maxBytes, log: log, kick: make(chan struct{}, 1)}
	hook := j.noteWrite
	for _, s := range stores {
		s.onWrite.Store(&hook)
	}
	return j
}

// GuardWrites makes every write to the janitor's stores claim its bytes under
// the cap first. A write that does not fit waits for an eviction pass and
// fails with ErrFull only if the pass could not make room for it. Use it for
// stores written directly; stores behind a TieredStore are reserved by it.
func (j *Janitor) GuardWrites() {
	for _, s := range j.stores {
		low := s.evictFirst
		r := Reserver(reserverFunc(func(n int64) (func(), bool) {
			if n > j.max {
				return nil, false
			}
			if release, ok := j.reserve(n, low); ok {
				return release, true
			}
			j.Sweep()
			return j.reserve(n, low)
		}))
		s.reserver.Store(&r)
	}
}

// ReserverFor returns a Reserver for fills and writes of one priority. A low
// priority one, for WithEvictFirst stores, only ever makes room by evicting
// evict-first files; when those do not suffice its reservation is refused and
// no other file is evicted for it.
func (j *Janitor) ReserverFor(low bool) Reserver {
	return reserverFunc(func(n int64) (func(), bool) { return j.reserve(n, low) })
}

type reserverFunc func(n int64) (func(), bool)

func (f reserverFunc) Reserve(n int64) (func(), bool) { return f(n) }

func (j *Janitor) noteWrite(n int64) {
	j.mu.Lock()
	j.known += n
	if j.sweeping {
		j.delta += n
	}
	over := j.known+j.reserved > j.max
	j.mu.Unlock()
	if over {
		j.kickSweep()
	}
}

func (j *Janitor) kickSweep() {
	select {
	case j.kick <- struct{}{}:
	default:
	}
}

// Reserve claims n bytes for a file about to be written, counted against the
// cap together with what is already on disk. It fails, and asks for an
// eviction pass, when the cap would be exceeded. The caller releases the
// reservation once the file is committed or abandoned.
func (j *Janitor) Reserve(n int64) (release func(), ok bool) { return j.reserve(n, false) }

func (j *Janitor) reserve(n int64, low bool) (release func(), ok bool) {
	j.mu.Lock()
	if n > j.max {
		j.mu.Unlock()
		return nil, false
	}
	if j.known+j.reserved+n > j.max {
		if low {
			j.wantedLow = max(j.wantedLow, n)
		} else {
			j.wanted = max(j.wanted, n)
		}
		j.mu.Unlock()
		j.kickSweep()
		return nil, false
	}
	j.reserved += n
	j.mu.Unlock()
	return func() {
		j.mu.Lock()
		j.reserved -= n
		j.mu.Unlock()
	}, true
}

// Run scans every interval, and immediately when writes push past the cap,
// until ctx is cancelled.
func (j *Janitor) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		j.Sweep()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-j.kick:
		}
	}
}

type diskFile struct {
	path  string
	size  int64
	mtime time.Time
	first bool
}

// Sweep evicts when files plus reservations are over the cap, or when a
// reservation was refused since the last sweep. It frees down to evictTarget of
// the cap, and further if a refused reservation needs more room than that
// leaves. Bytes committed while it runs are added to what it measured instead
// of being overwritten. It returns the bytes removed.
func (j *Janitor) Sweep() int64 {
	j.sweepMu.Lock()
	defer j.sweepMu.Unlock()
	j.mu.Lock()
	wanted, wantedLow := j.wanted, j.wantedLow
	j.wanted, j.wantedLow = 0, 0
	j.sweeping, j.delta = true, 0
	j.mu.Unlock()

	files, total := j.scan()
	var removed int64
	defer func() {
		j.mu.Lock()
		j.known = total + j.delta
		j.sweeping = false
		j.mu.Unlock()
		if removed > 0 && j.log != nil {
			j.log.Info("disk tier evicted", "bytes", removed, "remaining", total, "cap", j.max)
		}
	}()

	reserved := func() int64 {
		j.mu.Lock()
		defer j.mu.Unlock()
		return j.reserved + j.delta
	}
	if total+reserved() <= j.max && wanted == 0 && wantedLow == 0 {
		return 0
	}
	sort.Slice(files, func(a, b int) bool {
		if files[a].first != files[b].first {
			return files[a].first
		}
		return files[a].mtime.Before(files[b].mtime)
	})
	target := int64(float64(j.max) * evictTarget)
	goalFor := func(need int64) int64 { return min(target, j.max-reserved()-need) }
	mainMayShrink := total+reserved() > j.max || wanted > 0
	for _, f := range files {
		goal := goalFor(wanted)
		if f.first {
			goal = goalFor(max(wanted, wantedLow))
		} else if !mainMayShrink {
			break
		}
		if total+reserved() <= goal {
			if f.first {
				continue
			}
			break
		}
		if !j.evict(f) {
			continue
		}
		total -= f.size
		removed += f.size
	}
	return removed
}

// evict removes f unless it changed since the scan. The path is first renamed
// aside, which is atomic, so a concurrent Replace cannot be deleted between a
// check and the removal: if the moved file is not the scanned one, it is put
// back unless something newer already took its place.
func (j *Janitor) evict(f diskFile) bool {
	if j.beforeEvict != nil {
		j.beforeEvict(f.path)
	}
	aside := filepath.Join(filepath.Dir(f.path), tmpPrefix+"evict-"+strconv.FormatInt(time.Now().UnixNano(), 36)+filepath.Base(f.path))
	if err := os.Rename(f.path, aside); err != nil {
		return false
	}
	if j.afterMove != nil {
		j.afterMove(f.path)
	}
	st, err := os.Stat(aside)
	if err == nil && st.ModTime().Equal(f.mtime) {
		return os.Remove(aside) == nil
	}
	_ = os.Link(aside, f.path)
	_ = os.Remove(aside)
	return false
}

func (j *Janitor) scan() ([]diskFile, int64) {
	var files []diskFile
	var total int64
	for i, s := range j.stores {
		_ = filepath.WalkDir(s.root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			if strings.HasPrefix(d.Name(), tmpPrefix) {
				if time.Since(info.ModTime()) > staleTmpAge {
					_ = os.Remove(p)
				}
				return nil
			}
			files = append(files, diskFile{path: p, size: info.Size(), mtime: info.ModTime(), first: s.evictFirst})
			total += info.Size()
			return nil
		})
		if j.afterRoot != nil {
			j.afterRoot(i)
		}
	}
	return files, total
}
