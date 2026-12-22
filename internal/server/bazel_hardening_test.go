package server_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"remote-cache/internal/auth"
	"remote-cache/internal/cache"
	"remote-cache/internal/metrics"
	"remote-cache/internal/server"
	"remote-cache/internal/store"
)

func recorderHandler(t *testing.T, spool string, opts ...setupOpt) http.Handler {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte("s:ecret"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	users := auth.NewStaticUsers(map[string]*auth.User{
		"main": {Username: "main", PasswordHash: h, Role: auth.RoleCIMain},
		"pr":   {Username: "pr", PasswordHash: h, Role: auth.RoleCIPR},
		"dev":  {Username: "dev", PasswordHash: h, Role: auth.RoleDeveloper},
	})
	root := t.TempDir()
	m, _ := store.NewDiskStore(filepath.Join(root, "main"))
	pr, _ := store.NewDiskStore(filepath.Join(root, "pr"))
	su := newSetup(t, append([]setupOpt{spoolDir(spool), bodyLimits(100, 10)}, opts...))
	return server.New(cache.New(m, pr), auth.New(users), metrics.New(), slog.New(slog.NewTextHandler(io.Discard, nil)), su.limits, su.spool)
}

func recorderCall(h http.Handler, method, path, user string, body io.Reader, chunk bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, body)
	if chunk {
		r.ContentLength = -1
	}
	if user != "" {
		r.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user+":s:ecret")))
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func sha(b string) string {
	s := sha256.Sum256([]byte(b))
	return hex.EncodeToString(s[:])
}

func TestSpoolFailureIsServerError(t *testing.T) {
	h := recorderHandler(t, filepath.Join(t.TempDir(), "not-created"))
	w := recorderCall(h, "PUT", "/cas/"+sha("x"), "pr", strings.NewReader("x"), false)
	if w.Code != 500 {
		t.Fatalf("unusable spool directory answered %d, want 500", w.Code)
	}
}

type failingBody struct{ err error }

func (f failingBody) Read([]byte) (int, error) { return 0, f.err }

func TestIncompleteBodyIsClientError(t *testing.T) {
	h := recorderHandler(t, t.TempDir())
	w := recorderCall(h, "PUT", "/cas/"+sha("x"), "pr", failingBody{io.ErrUnexpectedEOF}, true)
	if w.Code != 400 {
		t.Fatalf("truncated body answered %d, want 400", w.Code)
	}
}

func TestRejectedUploadsLeaveNoSpoolFiles(t *testing.T) {
	root := t.TempDir()
	h := recorderHandler(t, root)
	for _, payload := range []string{"wrong", strings.Repeat("a", 101)} {
		w := recorderCall(h, "PUT", "/cas/"+sha("x"), "pr", strings.NewReader(payload), true)
		if w.Code != 400 && w.Code != 413 {
			t.Fatalf("status %d", w.Code)
		}
		if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
			t.Fatalf("spool leftovers: %v, %v", files, err)
		}
	}
	if w := recorderCall(h, "PUT", "/cas/"+sha("x"), "pr", failingBody{io.ErrUnexpectedEOF}, true); w.Code != 400 {
		t.Fatal(w.Code)
	}
	if files, _ := os.ReadDir(root); len(files) != 0 {
		t.Fatalf("spool leftovers after failed read: %v", files)
	}
}

func TestColonSecretAndOddPaths(t *testing.T) {
	h := recorderHandler(t, t.TempDir())
	hash := strings.Repeat("a", 64)
	if w := recorderCall(h, "PUT", "/ac/"+hash, "pr", strings.NewReader("pr"), false); w.Code != 200 {
		t.Fatalf("colon secret rejected: %d", w.Code)
	}
	for _, m := range []string{"GET", "HEAD"} {
		if w := recorderCall(h, m, "/ac/"+hash, "main", nil, false); w.Code != 404 {
			t.Fatalf("pr entry visible to main: %d", w.Code)
		}
	}
	for _, path := range []string{"/cas/%2e%2e", "/cas/%2f", "/cas/%5c", "/cas/%00", "/v1/cache/%2e%2e", "/v1/cache/%2f"} {
		for _, m := range []string{"GET", "HEAD", "PUT"} {
			if w := recorderCall(h, m, path, "pr", strings.NewReader("x"), false); w.Code != 400 && w.Code != 404 {
				t.Errorf("%s %s -> %d", m, path, w.Code)
			}
		}
	}
}

func TestACReplaceStaysWithinOwnLevel(t *testing.T) {
	e := newTestEnv(t)
	url := e.srv.URL + "/ac/" + sum([]byte("action"))

	call(t, "PUT", url, basic(e, "ci-main"), []byte("main-1"))
	call(t, "PUT", url, basic(e, "ci-pr"), []byte("pr-1"))
	if st, _ := call(t, "PUT", url, basic(e, "ci-pr"), []byte("pr-2")); st != 200 {
		t.Fatalf("ci-pr replace: %d", st)
	}
	if _, got := call(t, "GET", url, basic(e, "ci-main"), nil); string(got) != "main-1" {
		t.Fatalf("ci-pr replace reached main: %q", got)
	}
	if _, got := call(t, "GET", url, basic(e, "ci-pr"), nil); string(got) != "main-1" {
		t.Fatalf("ci-pr must still prefer main: %q", got)
	}
	if st, _ := call(t, "PUT", url, basic(e, "ci-main"), []byte("main-2")); st != 200 {
		t.Fatalf("ci-main replace: %d", st)
	}
	for _, u := range []string{"ci-main", "ci-pr", "dev"} {
		if _, got := call(t, "GET", url, basic(e, u), nil); string(got) != "main-2" {
			t.Fatalf("%s reads %q after ci-main replace", u, got)
		}
	}
	if st, _ := call(t, "PUT", url, basic(e, "dev"), []byte("dev")); st != 403 {
		t.Fatalf("developer replace: %d", st)
	}
	if _, got := call(t, "GET", url, basic(e, "dev"), nil); string(got) != "main-2" {
		t.Fatalf("developer write took effect: %q", got)
	}
}

func TestACNeverEntersDiskTier(t *testing.T) {
	var fastMain *store.DiskStore
	var rootDir string
	e := newTestEnvWith(t, func(root string) (store.Store, store.Store) {
		rootDir = root
		mk := func(level string) (*store.DiskStore, *store.DiskStore, store.Store) {
			fast, _ := store.NewDiskStore(filepath.Join(root, "fast", level), store.WithAccessTracking())
			back, _ := store.NewDiskStore(filepath.Join(root, "backing", level))
			return fast, back, store.NewTieredStore(fast, back, store.WithCacheable(cache.Immutable))
		}
		var m, p store.Store
		fastMain, _, m = mk("main")
		_, _, p = mk("pr")
		return m, p
	})
	ac := e.srv.URL + "/ac/" + sum([]byte("a"))
	blob := []byte("immutable blob")
	cas := e.srv.URL + "/cas/" + sum(blob)

	call(t, "PUT", ac, basic(e, "ci-main"), []byte("v1"))
	call(t, "PUT", cas, basic(e, "ci-main"), blob)
	call(t, "GET", ac, basic(e, "ci-main"), nil)
	call(t, "PUT", ac, basic(e, "ci-main"), []byte("v2"))
	if _, got := call(t, "GET", ac, basic(e, "ci-main"), nil); string(got) != "v2" {
		t.Fatalf("stale action result: %q", got)
	}
	acKey := cache.BazelKey(cache.BazelAction, sum([]byte("a")))
	if ok, _ := fastMain.Has(context.Background(), acKey); ok {
		t.Fatal("action result was cached on disk")
	}
	if ok, _ := fastMain.Has(context.Background(), cache.BazelKey(cache.BazelBlob, sum(blob))); !ok {
		t.Fatal("blob missing from the disk tier")
	}

	if err := os.Remove(filepath.Join(rootDir, "backing", "main", "bazel", "blob", sum(blob)[:2], sum(blob))); err != nil {
		t.Fatal(err)
	}
	if st, _ := call(t, "HEAD", cas, basic(e, "ci-main"), nil); st != 404 {
		t.Fatalf("HEAD must reflect the backing store: %d", st)
	}
	if st, got := call(t, "GET", cas, basic(e, "ci-main"), nil); st != 200 || !bytes.Equal(got, blob) {
		t.Fatalf("GET may still be served from the disk tier: %d", st)
	}
}

func TestDeclaredOversizeAnswers413Immediately(t *testing.T) {
	e := newTestEnv(t, bodyLimits(100, 10))
	pr, pw := io.Pipe()
	defer pw.Close()
	req, _ := http.NewRequest("PUT", e.srv.URL+"/cas/"+sha("x"), pr)
	req.ContentLength = 1 << 20
	req.Header.Set("Authorization", basic(e, "ci-main"))
	resp := doWithin(t, req, 3*time.Second)
	if resp.StatusCode != 413 {
		t.Fatalf("got %d, want 413 without reading the body", resp.StatusCode)
	}
}

func TestChunkedOversizeAnswers413WithoutWaitingForEOF(t *testing.T) {
	e := newTestEnv(t, bodyLimits(100, 10))
	pr, pw := io.Pipe()
	defer pw.Close()
	go func() { _, _ = pw.Write(bytes.Repeat([]byte("x"), 300)) }()
	req, _ := http.NewRequest("PUT", e.srv.URL+"/cas/"+sha("x"), pr)
	req.ContentLength = -1
	req.Header.Set("Authorization", basic(e, "ci-main"))
	resp := doWithin(t, req, 3*time.Second)
	if resp.StatusCode != 413 {
		t.Fatalf("got %d, want 413 before the body ends", resp.StatusCode)
	}
	if !resp.Close {
		t.Error("connection must be closed after an aborted upload")
	}
}

func doWithin(t *testing.T, req *http.Request, d time.Duration) *http.Response {
	t.Helper()
	type result struct {
		resp *http.Response
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		ch <- result{resp, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatal(r.err)
		}
		t.Cleanup(func() { r.resp.Body.Close() })
		return r.resp
	case <-time.After(d):
		t.Fatalf("no response within %s", d)
		return nil
	}
}

func TestStalledUploadTimesOutAndLeavesNoSpool(t *testing.T) {
	spool := t.TempDir()
	e := newTestEnv(t, spoolDir(spool), idleTimeout(150*time.Millisecond))
	pr, pw := io.Pipe()
	defer pw.Close()
	go func() { _, _ = pw.Write([]byte("ab")) }()
	req, _ := http.NewRequest("PUT", e.srv.URL+"/cas/"+sha("x"), pr)
	req.ContentLength = -1
	req.Header.Set("Authorization", basic(e, "ci-main"))
	resp := doWithin(t, req, 3*time.Second)
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("got %d, want 408", resp.StatusCode)
	}
	if files, _ := os.ReadDir(spool); len(files) != 0 {
		t.Fatalf("spool leftovers: %v", files)
	}
}

func TestSlowButProgressingUploadSucceeds(t *testing.T) {
	e := newTestEnv(t, idleTimeout(300*time.Millisecond))
	data := []byte("0123456789")
	pr, pw := io.Pipe()
	go func() {
		for _, b := range data {
			_, _ = pw.Write([]byte{b})
			time.Sleep(100 * time.Millisecond)
		}
		pw.Close()
	}()
	req, _ := http.NewRequest("PUT", e.srv.URL+"/cas/"+sum(data), pr)
	req.ContentLength = -1
	req.Header.Set("Authorization", basic(e, "ci-main"))
	if resp := doWithin(t, req, 5*time.Second); resp.StatusCode != 200 {
		t.Fatalf("upload that keeps progressing was cut: %d", resp.StatusCode)
	}
}

func TestSpoolBudgetAnswers503AndRecovers(t *testing.T) {
	e := newTestEnv(t, bodyLimits(100, 10), spoolBytes(150, 150))
	hold, hw := io.Pipe()
	go func() { _, _ = hw.Write([]byte("x")) }()
	first, _ := http.NewRequest("PUT", e.srv.URL+"/cas/"+sha("x"), hold)
	first.ContentLength = -1
	first.Header.Set("Authorization", basic(e, "ci-main"))
	firstDone := make(chan int, 1)
	go func() {
		resp, err := http.DefaultClient.Do(first)
		if err != nil {
			firstDone <- -1
			return
		}
		resp.Body.Close()
		firstDone <- resp.StatusCode
	}()

	time.Sleep(400 * time.Millisecond)
	if code, _ := call(t, "PUT", e.srv.URL+"/cas/"+sha("y"), basic(e, "ci-main"), []byte("y"), chunked()); code != 503 {
		t.Fatalf("second upload answered %d, want 503 while the budget is held", code)
	}
	hw.Close()
	select {
	case code := <-firstDone:
		if code != 200 {
			t.Fatalf("held upload finished with %d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("held upload never finished")
	}
	if st, _ := call(t, "PUT", e.srv.URL+"/cas/"+sum([]byte("y")), basic(e, "ci-main"), []byte("y"), chunked()); st != 200 {
		t.Fatalf("budget not released: %d", st)
	}
}

func TestHTTPDisconnectedDownloadDoesNotPublishPartialTier(t *testing.T) {
	root := t.TempDir()
	f, _ := store.NewDiskStore(filepath.Join(root, "fast"))
	b, _ := store.NewDiskStore(filepath.Join(root, "backing"))
	pr, _ := store.NewDiskStore(filepath.Join(root, "pr"))
	data := bytes.Repeat([]byte("x"), 16<<20)
	hash := sum(data)
	key := cache.BazelKey(cache.BazelBlob, hash)
	if err := b.Put(context.Background(), key, bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	h, _ := bcrypt.GenerateFromPassword([]byte("secret"), bcrypt.MinCost)
	users := auth.NewStaticUsers(map[string]*auth.User{"main": {Username: "main", PasswordHash: h, Role: auth.RoleCIMain}})
	handler := server.New(cache.New(store.NewTieredStore(f, b), pr), auth.New(users), metrics.New(), slog.New(slog.NewTextHandler(io.Discard, nil)), server.DefaultLimits(), t.TempDir())
	done := make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		handler.ServeHTTP(w, r)
	})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	go srv.Serve(ln)
	req, _ := http.NewRequest("GET", "http://"+ln.Addr().String()+"/cas/"+hash, nil)
	req.SetBasicAuth("main", "secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(resp.Body, make([]byte, 1024)); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("download did not stop after disconnect")
	}
	if ok, _ := f.Has(context.Background(), key); ok {
		t.Fatal("partial file published")
	}
	files := 0
	_ = filepath.WalkDir(filepath.Join(root, "fast"), func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files++
		}
		return nil
	})
	if files != 0 {
		t.Fatalf("%d temporary files left after disconnect", files)
	}
}
