package store

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

type DiskStore struct {
	root string
}

func NewDiskStore(root string) (*DiskStore, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("create cache root: %w", err)
	}
	return &DiskStore{root: root}, nil
}

func (s *DiskStore) path(hash string) (dir, file string) {
	shard := hash
	if len(hash) > 2 {
		shard = hash[:2]
	}
	dir = filepath.Join(s.root, shard)
	file = filepath.Join(dir, hash)
	return
}

func (s *DiskStore) Get(hash string) (io.ReadCloser, int64, error) {
	_, p := s.path(hash)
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
	return f, st.Size(), nil
}

func (s *DiskStore) Has(hash string) (bool, error) {
	_, p := s.path(hash)
	_, err := os.Stat(p)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func (s *DiskStore) Put(hash string, r io.Reader, size int64) error {
	dir, final := s.path(hash)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if _, err := os.Stat(final); err == nil {
		return ErrAlreadyExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }

	written, err := io.Copy(tmp, r)
	if err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if size > 0 && written != size {
		tmp.Close()
		cleanup()
		return fmt.Errorf("short write: got %d bytes, expected %d", written, size)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}

	if err := os.Rename(tmpPath, final); err != nil {
		cleanup()
		return err
	}
	return nil
}
