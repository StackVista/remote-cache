package main

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"remote-cache/internal/auth"
)

func TestCostMatchesServer(t *testing.T) {
	if cost != auth.Cost {
		t.Fatalf("hashpw cost %d, server accepts only %d", cost, auth.Cost)
	}
	if cost < bcrypt.MinCost || cost > bcrypt.MaxCost {
		t.Fatalf("invalid bcrypt cost %d", cost)
	}
}

func TestReadPasswordFirstLine(t *testing.T) {
	p := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(p, []byte("tok\nignored\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	pw, err := readPassword(f)
	if err != nil || string(pw) != "tok" {
		t.Fatalf("got %q, %v", pw, err)
	}
}
