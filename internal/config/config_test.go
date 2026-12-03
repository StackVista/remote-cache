package config_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"remote-cache/internal/auth"
	"remote-cache/internal/config"
)

func writeUsers(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

var hashes sync.Map

// mustHash memoizes because cost-12 hashing is slow, especially under -race.
func mustHash(t *testing.T, pw string) string {
	t.Helper()
	if h, ok := hashes.Load(pw); ok {
		return h.(string)
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pw), auth.Cost)
	if err != nil {
		t.Fatal(err)
	}
	hashes.Store(pw, string(h))
	return string(h)
}

func TestLoadValid(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "users.yaml")
	writeUsers(t, p, fmt.Sprintf(`
users:
  - username: ci-main
    password: %q
    role: ci-main
  - username: alice
    password: %q
    role: developer
`, mustHash(t, "s1"), mustHash(t, "s2")))
	users, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if users.Len() != 2 {
		t.Fatalf("want 2 users, got %d", users.Len())
	}
}

func TestLoadRejects(t *testing.T) {
	dir := t.TempDir()
	hash := mustHash(t, "x")
	cases := map[string]string{
		"bad role": fmt.Sprintf(`
users:
  - username: u
    password: %q
    role: nobody
`, hash),
		"duplicate username": fmt.Sprintf(`
users:
  - username: u
    password: %q
    role: developer
  - username: u
    password: %q
    role: developer
`, hash, hash),
		"empty username": fmt.Sprintf(`
users:
  - username: ""
    password: %q
    role: developer
`, hash),
		"empty password": `
users:
  - username: u
    password: ""
    role: developer
`,
		"plaintext password (not bcrypt)": `
users:
  - username: u
    password: hunter2
    role: developer
`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(dir, "users-"+strings.ReplaceAll(name, " ", "-")+".yaml")
			writeUsers(t, p, body)
			if _, err := config.Load(p); err == nil {
				t.Fatal("expected error, got nil")
			}
		})
	}
}

func TestWatcherReloads(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "users.yaml")
	initial := fmt.Sprintf(`
users:
  - username: a
    password: %q
    role: developer
`, mustHash(t, "pwA"))
	writeUsers(t, p, initial)
	w, err := config.NewWatcher(p)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	go w.Run(ctx, 20*time.Millisecond, log)

	time.Sleep(30 * time.Millisecond)
	future := time.Now().Add(2 * time.Second)
	updated := fmt.Sprintf(`
users:
  - username: a
    password: %q
    role: developer
  - username: b
    password: %q
    role: ci-pr
`, mustHash(t, "pwA"), mustHash(t, "pwB"))
	writeUsers(t, p, updated)
	if err := os.Chtimes(p, future, future); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := w.Lookup("b"); ok {
			// also exercise the auth.UserSource shape
			var _ auth.UserSource = w
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("watcher did not pick up new user")
}

func TestWatcherKeepsPreviousOnError(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "users.yaml")
	writeUsers(t, p, fmt.Sprintf(`
users:
  - username: a
    password: %q
    role: developer
`, mustHash(t, "pw")))
	w, err := config.NewWatcher(p)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	go w.Run(ctx, 20*time.Millisecond, log)

	time.Sleep(30 * time.Millisecond)
	future := time.Now().Add(2 * time.Second)
	writeUsers(t, p, `:::not yaml:::`)
	if err := os.Chtimes(p, future, future); err != nil {
		t.Fatal(err)
	}

	time.Sleep(200 * time.Millisecond)
	if _, ok := w.Lookup("a"); !ok {
		t.Fatal("watcher dropped previous config on parse error")
	}
}

func TestLoadRejectsNonBcryptWithoutLeaking(t *testing.T) {
	for name, pw := range map[string]string{
		"plaintext": "hunter2-plaintext",
		"sha256":    "sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		"truncated": mustHash(t, "x")[:30],
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "users.yaml")
			writeUsers(t, p, fmt.Sprintf("users:\n  - username: u\n    password: %q\n    role: developer\n", pw))
			_, err := config.Load(p)
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), `"u"`) {
				t.Fatalf("error does not name the user: %v", err)
			}
			if strings.Contains(err.Error(), pw) {
				t.Fatalf("error leaks the hash: %v", err)
			}
		})
	}
}

func TestLoadRejectsOtherBcryptCost(t *testing.T) {
	h, err := bcrypt.GenerateFromPassword([]byte("x"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "users.yaml")
	writeUsers(t, p, fmt.Sprintf("users:\n  - username: u\n    password: %q\n    role: developer\n", h))
	if _, err := config.Load(p); err == nil || !strings.Contains(err.Error(), "must be 12") {
		t.Fatalf("want cost error, got %v", err)
	}
}
