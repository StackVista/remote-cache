// Package config loads the users YAML file and hot-reloads it on disk changes.
// The Watcher's snapshot satisfies auth.UserSource so the authenticator can
// look up users without ever blocking on a reload.
package config

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync/atomic"
	"time"

	"go.yaml.in/yaml/v3"
	"golang.org/x/crypto/bcrypt"

	"remote-cache/internal/auth"
)

// Users is an immutable snapshot of the users config.
type Users struct {
	byName map[string]*auth.User
}

func (u *Users) Len() int { return len(u.byName) }

type fileDoc struct {
	Users []entry `yaml:"users"`
}

type entry struct {
	Username string    `yaml:"username"`
	Password string    `yaml:"password"` // bcrypt hash, not plaintext
	Role     auth.Role `yaml:"role"`
}

// Load reads and validates the YAML users file at path.
func Load(path string) (*Users, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read users config: %w", err)
	}
	var doc fileDoc
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("parse users config: %w", err)
	}
	users := make(map[string]*auth.User, len(doc.Users))
	for i, e := range doc.Users {
		if e.Username == "" {
			return nil, fmt.Errorf("users[%d]: empty username", i)
		}
		if e.Password == "" {
			return nil, fmt.Errorf("users[%d] %q: empty password (must be bcrypt hash)", i, e.Username)
		}
		hash := []byte(e.Password)
		if cost, err := bcrypt.Cost(hash); err != nil {
			return nil, fmt.Errorf("users[%d] %q: password is not a valid bcrypt hash (use `remote-cache-hashpw` or `htpasswd -nBC %d user`): %w", i, e.Username, auth.Cost, err)
		} else if cost != auth.Cost {
			return nil, fmt.Errorf("users[%d] %q: bcrypt cost %d, must be %d (use `remote-cache-hashpw`)", i, e.Username, cost, auth.Cost)
		}
		if !e.Role.Valid() {
			return nil, fmt.Errorf("users[%d] %q: invalid role %q", i, e.Username, e.Role)
		}
		if _, dup := users[e.Username]; dup {
			return nil, fmt.Errorf("users[%d]: duplicate username %q", i, e.Username)
		}
		users[e.Username] = &auth.User{
			Username:     e.Username,
			PasswordHash: hash,
			Role:         e.Role,
		}
	}
	return &Users{byName: users}, nil
}

// Watcher holds the current users snapshot and reloads it from disk when the
// file's mtime changes. The zero value is not usable — construct via NewWatcher.
type Watcher struct {
	path string
	snap atomic.Pointer[Users]
}

// NewWatcher loads the initial snapshot synchronously. Use Run to start the
// background reload loop.
func NewWatcher(path string) (*Watcher, error) {
	initial, err := Load(path)
	if err != nil {
		return nil, err
	}
	w := &Watcher{path: path}
	w.snap.Store(initial)
	return w, nil
}

// Snapshot returns the current users snapshot.
func (w *Watcher) Snapshot() *Users { return w.snap.Load() }

// Lookup satisfies auth.UserSource.
func (w *Watcher) Lookup(name string) (*auth.User, bool) {
	snap := w.snap.Load()
	if snap == nil {
		return nil, false
	}
	u, ok := snap.byName[name]
	return u, ok
}

// Run polls path's mtime every interval and replaces the snapshot when it
// changes. Parse failures are logged; the last good snapshot keeps serving.
// Returns when ctx is cancelled.
func (w *Watcher) Run(ctx context.Context, interval time.Duration, log *slog.Logger) {
	st, err := os.Stat(w.path)
	var lastMtime time.Time
	if err == nil {
		lastMtime = st.ModTime()
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		st, err := os.Stat(w.path)
		if err != nil {
			log.Warn("users config stat failed", "path", w.path, "err", err)
			continue
		}
		if st.ModTime().Equal(lastMtime) {
			continue
		}
		next, err := Load(w.path)
		if err != nil {
			log.Error("users config reload failed; keeping previous", "path", w.path, "err", err)
			continue
		}
		w.snap.Store(next)
		lastMtime = st.ModTime()
		log.Info("users config reloaded", "path", w.path, "users", next.Len())
	}
}
