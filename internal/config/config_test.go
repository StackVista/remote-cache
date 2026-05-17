package config_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"cache-nx/internal/auth"
	"cache-nx/internal/config"
)

func writeUsers(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustHash(t *testing.T, pw string) string {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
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
	if err := os.Chtimes(p, future, future); err != nil {
		t.Fatal(err)
	}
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
