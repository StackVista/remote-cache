package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"remote-cache/internal/auth"
	"remote-cache/internal/cache"
	"remote-cache/internal/settings"
)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestDiskBackendCapEvictsLeastRecentlyRead(t *testing.T) {
	c, janitor, err := buildCache(settings.Storage{Backend: "disk", DiskDir: t.TempDir(), DiskMaxBytes: 1000}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if janitor == nil {
		t.Fatal("expected a janitor for a capped disk backend")
	}
	payload := bytes.Repeat([]byte("x"), 400)
	keys := []string{"bazel/blob/a", "bazel/blob/b", "bazel/blob/c"}
	put := func(k string) error {
		_, err := c.Put(context.Background(), auth.RoleCIMain, k, bytes.NewReader(payload), int64(len(payload)))
		return err
	}
	for _, k := range keys[:2] {
		if err := put(k); err != nil {
			t.Fatal(err)
		}
	}
	if err := put(keys[2]); err != nil {
		t.Fatalf("a write over the cap evicts the least recently read entry: %v", err)
	}

	var present int
	for _, k := range keys {
		if res, err := c.Has(context.Background(), auth.RoleCIMain, k); err != nil {
			t.Fatal(err)
		} else if res.Found {
			present++
		}
	}
	if present != 2 {
		t.Fatalf("%d of 3 entries present, want 2 (800 bytes under a 1000 byte cap)", present)
	}
}

func TestDiskBackendWithoutCapKeepsEverything(t *testing.T) {
	c, janitor, err := buildCache(settings.Storage{Backend: "disk", DiskDir: t.TempDir()}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if janitor != nil {
		t.Fatal("no cap, no janitor")
	}
	if _, err := c.Put(context.Background(), auth.RoleCIMain, cache.BazelKey(cache.BazelBlob, "a"), strings.NewReader("hi"), 2); err != nil {
		t.Fatal(err)
	}
}

func TestDiskBackendWithTier(t *testing.T) {
	c, janitor, err := buildCache(settings.Storage{Backend: "disk", DiskDir: t.TempDir(), TierDir: t.TempDir(), TierMaxBytes: 1000}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if janitor == nil {
		t.Fatal("a disk tier has a janitor")
	}
	if _, err := c.Put(context.Background(), auth.RoleCIMain, cache.BazelKey(cache.BazelBlob, "a"), strings.NewReader("hi"), 2); err != nil {
		t.Fatal(err)
	}
}

func TestServeWaitsForInFlightRequestOnShutdown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	started, release := make(chan struct{}), make(chan struct{})
	srv := &http.Server{Addr: addr, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, "done")
	})}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serve(ctx, srv, 5*time.Second, discard()) }()

	var body string
	reqDone := make(chan error, 1)
	go func() {
		var resp *http.Response
		var err error
		for range 100 {
			if resp, err = http.Get("http://" + addr); err == nil || errors.Is(err, io.EOF) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			body = string(b)
		}
		reqDone <- err
	}()

	<-started
	cancel()
	select {
	case <-served:
		t.Fatal("serve returned while a request was in flight")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	if err := <-reqDone; err != nil || body != "done" {
		t.Fatalf("in-flight request cut: %v %q", err, body)
	}
}
