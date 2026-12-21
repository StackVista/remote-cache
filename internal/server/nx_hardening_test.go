package server_test

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"remote-cache/internal/auth"
	"remote-cache/internal/cache"
	"remote-cache/internal/metrics"
	"remote-cache/internal/server"
	"remote-cache/internal/store"
)

func TestNxOversizeAnswers413AndStoresNothing(t *testing.T) {
	spool := t.TempDir()
	e := newTestEnv(t, spoolDir(spool), bodyLimits(100, 10))
	big := bytes.Repeat([]byte("x"), 101)

	if st, _ := call(t, "PUT", e.srv.URL+"/v1/cache/declared", basic(e, "ci-main"), big); st != 413 {
		t.Fatalf("declared length: got %d, want 413", st)
	}
	if st, _ := call(t, "PUT", e.srv.URL+"/v1/cache/chunked", basic(e, "ci-main"), big, chunked()); st != 411 {
		t.Fatalf("chunked: got %d, want 411", st)
	}
	for _, h := range []string{"declared", "chunked"} {
		if st, _ := call(t, "GET", e.srv.URL+"/v1/cache/"+h, basic(e, "ci-main"), nil); st != 404 {
			t.Errorf("%s was stored: %d", h, st)
		}
	}
	if files, _ := os.ReadDir(spool); len(files) != 0 {
		t.Fatalf("spool leftovers: %v", files)
	}
	if st, _ := call(t, "PUT", e.srv.URL+"/v1/cache/fits", basic(e, "ci-main"), big[:100]); st != 200 {
		t.Fatalf("body at the limit: got %d", st)
	}
}

func TestNxStalledUploadTimesOutAndStoresNothing(t *testing.T) {
	spool := t.TempDir()
	e := newTestEnv(t, spoolDir(spool), idleTimeout(150*time.Millisecond))
	pr, pw := io.Pipe()
	defer pw.Close()
	go func() { _, _ = pw.Write([]byte("ab")) }()
	req, _ := http.NewRequest("PUT", e.srv.URL+"/v1/cache/stalled", pr)
	req.ContentLength = 10
	req.Header.Set("Authorization", basic(e, "ci-main"))
	if resp := doWithin(t, req, 3*time.Second); resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("got %d, want 408", resp.StatusCode)
	}
	if st, _ := call(t, "GET", e.srv.URL+"/v1/cache/stalled", basic(e, "ci-main"), nil); st != 404 {
		t.Fatalf("stalled upload was stored: %d", st)
	}
	if files, _ := os.ReadDir(spool); len(files) != 0 {
		t.Fatalf("spool leftovers: %v", files)
	}
}

func TestUnroutedMethodsShareOneMetricLabel(t *testing.T) {
	m, _ := store.NewDiskStore(filepath.Join(t.TempDir(), "main"))
	pr, _ := store.NewDiskStore(filepath.Join(t.TempDir(), "pr"))
	h := server.New(cache.New(m, pr), auth.New(auth.NewStaticUsers(nil)), metrics.New(), slog.New(slog.NewTextHandler(io.Discard, nil)), server.DefaultLimits(), t.TempDir())
	for _, method := range []string{"BREW", "PURGE", "PROPFIND"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, "/v1/cache/abc", nil))
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	out := w.Body.String()
	for _, raw := range []string{"BREW", "PURGE", "PROPFIND"} {
		if strings.Contains(out, `"`+raw+`"`) {
			t.Errorf("raw method %s became a label", raw)
		}
	}
	if !strings.Contains(out, `method="other"`) {
		t.Error("no method=\"other\" series")
	}
}
