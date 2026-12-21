package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// touchInterval bounds how often a read bumps the mtime that the janitor uses
// as its last-used time.
const touchInterval = time.Minute

type DiskStore struct {
	root       string
	track      bool
	evictFirst bool
	onWrite    atomic.Pointer[func(int64)]
	reserver   atomic.Pointer[Reserver]
}

type DiskOption func(*DiskStore)

// WithAccessTracking makes reads bump the file mtime so a Janitor can evict
// the least recently read files first.
func WithAccessTracking() DiskOption {
	return func(s *DiskStore) { s.track = true }
}

// WithEvictFirst makes a Janitor take this store's files before any other
// store's, whatever their age. It is for the level that untrusted writers fill.
func WithEvictFirst() DiskOption {
	return func(s *DiskStore) { s.evictFirst = true }
}

func NewDiskStore(root string, opts ...DiskOption) (*DiskStore, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("create cache root: %w", err)
	}
	s := &DiskStore{root: root}
	for _, o := range opts {
		o(s)
	}
	return s, nil
}

var errInvalidKey = errors.New("invalid cache key")

// path maps a "/"-separated key to its file: the leading segments are
// directories and the last is the hash, sharded by its first two characters.
func (s *DiskStore) path(key string) (dir, file string, err error) {
	segs := strings.Split(key, "/")
	for _, seg := range segs {
		if !validSegment(seg) {
			return "", "", errInvalidKey
		}
	}
	hash := segs[len(segs)-1]
	shard := hash
	if len(hash) > 2 {
		shard = hash[:2]
	}
	parts := append([]string{s.root}, segs[:len(segs)-1]...)
	dir = filepath.Join(append(parts, shard)...)
	return dir, filepath.Join(dir, hash), nil
}

func validSegment(seg string) bool {
	return seg != "" && seg != "." && seg != ".." && !strings.ContainsAny(seg, "\\\x00")
}

func (s *DiskStore) Get(_ context.Context, hash string) (io.ReadCloser, int64, error) {
	_, p, err := s.path(hash)
	if err != nil {
		return nil, 0, ErrNotFound
	}
	f, err := os.Open(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, ErrNotFound
		}
		return nil, 0, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	s.touch(p, st.ModTime())
	return f, st.Size(), nil
}

func (s *DiskStore) Has(_ context.Context, hash string) (bool, error) {
	_, p, err := s.path(hash)
	if err != nil {
		return false, nil
	}
	st, err := os.Stat(p)
	if err == nil {
		s.touch(p, st.ModTime())
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func (s *DiskStore) touch(p string, mtime time.Time) {
	if !s.track {
		return
	}
	if now := time.Now(); now.Sub(mtime) > touchInterval {
		_ = os.Chtimes(p, now, now)
	}
}

// Put stores the entry only if absent. Publishing is link(2), which fails with
// EEXIST instead of replacing, so concurrent Puts cannot overwrite each other.
func (s *DiskStore) Put(_ context.Context, hash string, r io.Reader, size int64) error {
	return s.write(hash, r, size, false)
}

// Replace atomically overwrites the entry (rename over the old file).
func (s *DiskStore) Replace(_ context.Context, hash string, r io.Reader, size int64) error {
	return s.write(hash, r, size, true)
}

func (s *DiskStore) Remove(hash string) error {
	_, p, err := s.path(hash)
	if err != nil {
		return nil
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *DiskStore) write(hash string, r io.Reader, size int64, replace bool) error {
	dir, final, err := s.path(hash)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if !replace {
		if _, err := os.Stat(final); err == nil {
			return ErrAlreadyExists
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}

	if r := s.reserver.Load(); r != nil && size > 0 {
		release, ok := (*r).Reserve(size)
		if !ok {
			return ErrFull
		}
		defer release()
	}

	tmp, err := os.CreateTemp(dir, tmpPrefix+"*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	written, err := io.Copy(tmp, r)
	if err != nil {
		tmp.Close()
		return err
	}
	if size > 0 && written != size {
		tmp.Close()
		return fmt.Errorf("short write: got %d bytes, expected %d", written, size)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	var replaced int64
	if replace {
		if st, statErr := os.Stat(final); statErr == nil {
			replaced = st.Size()
		}
		err = os.Rename(tmpPath, final)
	} else {
		err = os.Link(tmpPath, final)
		if errors.Is(err, os.ErrExist) {
			return ErrAlreadyExists
		}
	}
	if err != nil {
		return err
	}
	// The entry is published; a failed directory sync only weakens durability.
	_ = syncDirFn(dir)
	if fn := s.onWrite.Load(); fn != nil {
		(*fn)(written - replaced)
	}
	return nil
}

var syncDirFn = syncDir

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// CleanTemp deletes every staging file under the store. Call it at startup,
// before serving, on a directory only this process writes to: the files belong
// to uploads that died with the previous process.
func (s *DiskStore) CleanTemp() (removed int) {
	_ = filepath.WalkDir(s.root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasPrefix(d.Name(), tmpPrefix) && os.Remove(p) == nil {
			removed++
		}
		return nil
	})
	return removed
}

const tmpPrefix = ".tmp-"
