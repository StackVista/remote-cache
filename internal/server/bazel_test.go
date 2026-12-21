package server_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"remote-cache/internal/cache"
	"remote-cache/internal/store"
)

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func basic(e *testEnv, user string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(e.tokenFor(user)))
}

func bearer(e *testEnv, user string) string {
	return "Bearer " + e.tokenFor(user)
}

type reqOpt func(*http.Request)

func chunked() reqOpt { return func(r *http.Request) { r.ContentLength = -1 } }

func call(t *testing.T, method, url, authz string, body []byte, opts ...reqOpt) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = io.NopCloser(bytes.NewReader(body))
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.ContentLength = int64(len(body))
	}
	if authz != "" {
		req.Header.Set("Authorization", authz)
	}
	for _, o := range opts {
		o(req)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, got
}

func TestBazelRoundTrip(t *testing.T) {
	e := newTestEnv(t)
	blob := []byte("compiled classes")
	ac := []byte("action-result-protobuf-bytes")
	cas := e.srv.URL + "/cas/" + sum(blob)
	acURL := e.srv.URL + "/ac/" + sum([]byte("action"))

	for _, authz := range []string{basic(e, "ci-main"), bearer(e, "ci-main")} {
		if st, _ := call(t, "HEAD", cas, authz, nil); st != 404 {
			t.Fatalf("head before put: %d", st)
		}
	}
	if st, _ := call(t, "PUT", cas, basic(e, "ci-main"), blob); st != 200 {
		t.Fatalf("put cas: %d", st)
	}
	if st, _ := call(t, "PUT", acURL, bearer(e, "ci-main"), ac); st != 200 {
		t.Fatalf("put ac: %d", st)
	}
	for url, want := range map[string][]byte{cas: blob, acURL: ac} {
		if st, _ := call(t, "HEAD", url, basic(e, "ci-main"), nil); st != 200 {
			t.Fatalf("head %s: %d", url, st)
		}
		st, got := call(t, "GET", url, basic(e, "ci-main"), nil)
		if st != 200 || !bytes.Equal(got, want) {
			t.Fatalf("get %s: %d %q", url, st, got)
		}
	}
}

func TestBazelAuth(t *testing.T) {
	e := newTestEnv(t)
	url := e.srv.URL + "/cas/" + sum([]byte("x"))
	for name, authz := range map[string]string{
		"none":         "",
		"bad basic":    "Basic " + base64.StdEncoding.EncodeToString([]byte("ci-main:wrong")),
		"unknown user": "Basic " + base64.StdEncoding.EncodeToString([]byte("nobody:s-main")),
	} {
		for _, m := range []string{"GET", "HEAD", "PUT"} {
			body := []byte("x")
			if m != "PUT" {
				body = nil
			}
			if st, _ := call(t, m, url, authz, body); st != 401 {
				t.Errorf("%s %s: got %d, want 401", name, m, st)
			}
		}
	}
}

func TestBazelInvalidHash(t *testing.T) {
	e := newTestEnv(t)
	for _, h := range []string{
		"abc",
		strings.Repeat("A", 64),
		strings.Repeat("g", 64),
		strings.Repeat("a", 63),
		strings.Repeat("a", 65),
		strings.Repeat("a", 40),
	} {
		for _, kind := range []string{"ac", "cas"} {
			if st, _ := call(t, "GET", e.srv.URL+"/"+kind+"/"+h, basic(e, "ci-main"), nil); st != 400 {
				t.Errorf("GET %s/%s: got %d, want 400", kind, h, st)
			}
			if st, _ := call(t, "PUT", e.srv.URL+"/"+kind+"/"+h, basic(e, "ci-main"), []byte("x")); st != 400 {
				t.Errorf("PUT %s/%s: got %d, want 400", kind, h, st)
			}
		}
	}
}

func TestBazelCASDigestMismatch(t *testing.T) {
	e := newTestEnv(t)
	good := []byte("the real content")
	url := e.srv.URL + "/cas/" + sum(good)

	if st, _ := call(t, "PUT", url, basic(e, "ci-main"), []byte("something else")); st != 400 {
		t.Fatalf("mismatch put: got %d, want 400", st)
	}
	if st, _ := call(t, "GET", url, basic(e, "ci-main"), nil); st != 404 {
		t.Fatalf("mismatch must store nothing: GET got %d", st)
	}
	if st, _ := call(t, "PUT", url, basic(e, "ci-main"), good); st != 200 {
		t.Fatalf("valid put: %d", st)
	}
	if st, _ := call(t, "PUT", url, basic(e, "ci-main"), []byte("something else")); st != 400 {
		t.Fatalf("mismatch against existing key: got %d, want 400", st)
	}
	if _, got := call(t, "GET", url, basic(e, "ci-main"), nil); !bytes.Equal(got, good) {
		t.Fatalf("existing content was replaced: %q", got)
	}
}

func TestBazelEmptyBlob(t *testing.T) {
	e := newTestEnv(t)
	url := e.srv.URL + "/cas/" + sum(nil)
	if st, _ := call(t, "PUT", url, basic(e, "ci-main"), []byte{}); st != 200 {
		t.Fatalf("put empty: %d", st)
	}
	if st, got := call(t, "GET", url, basic(e, "ci-main"), nil); st != 200 || len(got) != 0 {
		t.Fatalf("get empty: %d %q", st, got)
	}
}

func TestBazelCASExistingIs2xxACReplaced(t *testing.T) {
	e := newTestEnv(t)
	blob := []byte("blob")
	cas := e.srv.URL + "/cas/" + sum(blob)
	ac := e.srv.URL + "/ac/" + sum([]byte("action"))

	for i := 0; i < 2; i++ {
		if st, _ := call(t, "PUT", cas, basic(e, "ci-main"), blob); st != 200 {
			t.Fatalf("cas put #%d: %d", i, st)
		}
	}
	if st, _ := call(t, "PUT", ac, basic(e, "ci-main"), []byte("first")); st != 200 {
		t.Fatalf("ac put: %d", st)
	}
	if st, _ := call(t, "PUT", ac, basic(e, "ci-main"), []byte("second")); st != 200 {
		t.Fatalf("ac re-put must answer 2xx: %d", st)
	}
	if _, got := call(t, "GET", ac, basic(e, "ci-main"), nil); string(got) != "second" {
		t.Fatalf("ac must be replaced by the same level's writer: %q", got)
	}
}

func TestBazelDeveloperReadOnly(t *testing.T) {
	e := newTestEnv(t)
	blob := []byte("blob")
	url := e.srv.URL + "/cas/" + sum(blob)

	if st, _ := call(t, "PUT", url, basic(e, "dev"), blob); st != 403 {
		t.Fatalf("developer put: got %d, want 403", st)
	}
	if st, _ := call(t, "GET", url, basic(e, "dev"), nil); st != 404 {
		t.Fatalf("developer upload must not be stored: %d", st)
	}
	if st, _ := call(t, "PUT", e.srv.URL+"/ac/"+sum(blob), basic(e, "dev"), blob); st != 403 {
		t.Fatalf("developer ac put: got %d, want 403", st)
	}
	call(t, "PUT", url, basic(e, "ci-main"), blob)
	if st, got := call(t, "GET", url, basic(e, "dev"), nil); st != 200 || !bytes.Equal(got, blob) {
		t.Fatalf("developer get: %d", st)
	}
}

func TestBazelMainReadRole(t *testing.T) {
	e := newTestEnv(t)
	main, pr := []byte("main blob"), []byte("pr blob")
	mainURL, prURL := e.srv.URL+"/cas/"+sum(main), e.srv.URL+"/cas/"+sum(pr)
	call(t, "PUT", mainURL, basic(e, "ci-main"), main)
	call(t, "PUT", prURL, basic(e, "ci-pr"), pr)

	if st, got := call(t, "GET", mainURL, basic(e, "ci-read"), nil); st != 200 || !bytes.Equal(got, main) {
		t.Fatalf("ci-main-read must read main: %d", st)
	}
	for _, m := range []string{"GET", "HEAD"} {
		if st, _ := call(t, m, prURL, basic(e, "ci-read"), nil); st != 404 {
			t.Errorf("ci-main-read %s sees the pr level: %d", m, st)
		}
	}
	fresh := []byte("fresh")
	for _, path := range []string{"/cas/" + sum(fresh), "/ac/" + sum(fresh)} {
		if st, _ := call(t, "PUT", e.srv.URL+path, basic(e, "ci-read"), fresh); st != 403 {
			t.Errorf("ci-main-read PUT %s: got %d, want 403", path, st)
		}
	}
	if st, _ := call(t, "GET", e.srv.URL+"/cas/"+sum(fresh), basic(e, "ci-main"), nil); st != 404 {
		t.Errorf("a refused ci-main-read write was stored: %d", st)
	}
}

func TestBazelDeveloperPRRole(t *testing.T) {
	e := newTestEnv(t)
	main, pr := []byte("main blob"), []byte("pr blob")
	mainURL, prURL := e.srv.URL+"/cas/"+sum(main), e.srv.URL+"/cas/"+sum(pr)
	call(t, "PUT", mainURL, basic(e, "ci-main"), main)
	call(t, "PUT", prURL, basic(e, "ci-pr"), pr)

	for url, want := range map[string][]byte{mainURL: main, prURL: pr} {
		if st, got := call(t, "GET", url, basic(e, "dev-pr"), nil); st != 200 || !bytes.Equal(got, want) {
			t.Errorf("developer-pr get %s: %d", url, st)
		}
	}
	if st, _ := call(t, "GET", prURL, basic(e, "dev"), nil); st != 404 {
		t.Errorf("developer sees the pr level: %d", st)
	}
	fresh := []byte("fresh")
	for _, path := range []string{"/cas/" + sum(fresh), "/ac/" + sum(fresh)} {
		if st, _ := call(t, "PUT", e.srv.URL+path, basic(e, "dev-pr"), fresh); st != 403 {
			t.Errorf("developer-pr PUT %s: got %d, want 403", path, st)
		}
		if st, _ := call(t, "GET", e.srv.URL+path, basic(e, "ci-pr"), nil); st != 404 {
			t.Errorf("a refused developer-pr PUT %s was stored: %d", path, st)
		}
	}
}

func TestBazelLevelIsolation(t *testing.T) {
	e := newTestEnv(t)
	poison := []byte("pr-built artifact")
	cas := e.srv.URL + "/cas/" + sum(poison)
	acKey := e.srv.URL + "/ac/" + sum([]byte("action"))

	if st, _ := call(t, "PUT", cas, basic(e, "ci-pr"), poison); st != 200 {
		t.Fatalf("ci-pr cas put: %d", st)
	}
	if st, _ := call(t, "PUT", acKey, basic(e, "ci-pr"), []byte("pr-result")); st != 200 {
		t.Fatalf("ci-pr ac put: %d", st)
	}

	for _, url := range []string{cas, acKey} {
		for _, m := range []string{"GET", "HEAD"} {
			if st, _ := call(t, m, url, basic(e, "ci-main"), nil); st != 404 {
				t.Errorf("ci-main %s %s sees a ci-pr write: %d", m, url, st)
			}
			if st, _ := call(t, m, url, basic(e, "ci-pr"), nil); st != 200 {
				t.Errorf("ci-pr %s %s: %d", m, url, st)
			}
			if st, _ := call(t, m, url, basic(e, "dev"), nil); st != 404 {
				t.Errorf("developer %s %s sees a ci-pr write: %d", m, url, st)
			}
		}
	}

	if st, _ := call(t, "PUT", acKey, basic(e, "ci-main"), []byte("main-result")); st != 200 {
		t.Fatalf("ci-main ac put must not be blocked by the pr entry: %d", st)
	}
	if _, got := call(t, "GET", acKey, basic(e, "ci-main"), nil); string(got) != "main-result" {
		t.Fatalf("ci-main reads %q", got)
	}
	if _, got := call(t, "GET", acKey, basic(e, "ci-pr"), nil); string(got) != "main-result" {
		t.Fatalf("ci-pr must prefer main: %q", got)
	}

	for _, p := range []string{"main", "pr"} {
		_, err := os.Stat(filepath.Join(e.root, p, "bazel", "blob"))
		if (p == "main") == (err == nil) {
			t.Errorf("level %s: unexpected bazel/blob dir state (err=%v)", p, err)
		}
	}
}

func TestBazelNamespaceDoesNotCollideWithNx(t *testing.T) {
	e := newTestEnv(t)
	hash := sum([]byte("k"))
	if st, _ := call(t, "PUT", e.srv.URL+"/v1/cache/"+hash, bearer(e, "ci-main"), []byte("nx")); st != 200 {
		t.Fatalf("nx put: %d", st)
	}
	if st, _ := call(t, "GET", e.srv.URL+"/cas/"+hash, basic(e, "ci-main"), nil); st != 404 {
		t.Fatalf("nx entry visible as cas: %d", st)
	}
	if st, _ := call(t, "GET", e.srv.URL+"/ac/"+hash, basic(e, "ci-main"), nil); st != 404 {
		t.Fatalf("nx entry visible as ac: %d", st)
	}
	if st, _ := call(t, "PUT", e.srv.URL+"/ac/"+hash, basic(e, "ci-main"), []byte("ac")); st != 200 {
		t.Fatalf("ac put: %d", st)
	}
	if _, got := call(t, "GET", e.srv.URL+"/v1/cache/"+hash, bearer(e, "ci-main"), nil); string(got) != "nx" {
		t.Fatalf("nx entry changed: %q", got)
	}
	if st, _ := call(t, "PUT", e.srv.URL+"/v1/cache/"+hash, bearer(e, "ci-main"), []byte("nx")); st != 409 {
		t.Fatalf("nx conflict behaviour changed: %d", st)
	}
	for _, p := range []string{
		filepath.Join("nx", hash[:2], hash),
		filepath.Join("bazel", "action", hash[:2], hash),
	} {
		if _, err := os.Stat(filepath.Join(e.root, "main", p)); err != nil {
			t.Errorf("expected stored file %s: %v", p, err)
		}
	}
}

func TestBazelPutWithoutContentLength(t *testing.T) {
	e := newTestEnv(t)
	blob := bytes.Repeat([]byte("chunked "), 1000)
	url := e.srv.URL + "/cas/" + sum(blob)
	if st, _ := call(t, "PUT", url, basic(e, "ci-main"), blob, chunked()); st != 200 {
		t.Fatalf("chunked put: %d", st)
	}
	if _, got := call(t, "GET", url, basic(e, "ci-main"), nil); !bytes.Equal(got, blob) {
		t.Fatal("chunked body not stored intact")
	}
	if st, _ := call(t, "PUT", e.srv.URL+"/cas/"+sum([]byte("a")), basic(e, "ci-main"), blob, chunked()); st != 400 {
		t.Fatalf("chunked digest mismatch: %d", st)
	}
}

func TestBazelBodyLimits(t *testing.T) {
	e := newTestEnv(t, bodyLimits(100, 10))
	big := bytes.Repeat([]byte("x"), 101)
	url := e.srv.URL + "/cas/" + sum(big)

	if st, _ := call(t, "PUT", url, basic(e, "ci-main"), big); st != 413 {
		t.Fatalf("declared length: got %d, want 413", st)
	}
	if st, _ := call(t, "PUT", url, basic(e, "ci-main"), big, chunked()); st != 413 {
		t.Fatalf("chunked: got %d, want 413", st)
	}
	if st, _ := call(t, "GET", url, basic(e, "ci-main"), nil); st != 404 {
		t.Fatalf("oversize body stored: %d", st)
	}
	ok := bytes.Repeat([]byte("y"), 100)
	if st, _ := call(t, "PUT", e.srv.URL+"/cas/"+sum(ok), basic(e, "ci-main"), ok); st != 200 {
		t.Fatalf("at-limit blob: %d", st)
	}
	acURL := e.srv.URL + "/ac/" + sum([]byte("a"))
	if st, _ := call(t, "PUT", acURL, basic(e, "ci-main"), []byte("12345678901")); st != 413 {
		t.Fatalf("ac over its own limit: %d", st)
	}
	if st, _ := call(t, "PUT", acURL, basic(e, "ci-main"), []byte("1234567890")); st != 200 {
		t.Fatalf("ac at limit: %d", st)
	}
}

func TestBazelMetrics(t *testing.T) {
	e := newTestEnv(t)
	blob := []byte("m")
	url := e.srv.URL + "/cas/" + sum(blob)
	call(t, "GET", url, basic(e, "dev"), nil)
	call(t, "PUT", url, basic(e, "ci-pr"), blob)
	call(t, "PUT", url, basic(e, "ci-pr"), blob)
	call(t, "PUT", url, basic(e, "dev"), blob)
	call(t, "GET", url, basic(e, "ci-pr"), nil)
	call(t, "PUT", url, basic(e, "ci-pr"), []byte("not m"))

	_, body := call(t, "GET", e.srv.URL+"/metrics", "", nil)
	for _, want := range []string{
		`cache_bazel_misses_total{kind="cas",role="developer"} 1`,
		`cache_bazel_hits_total{kind="cas",level="pr",role="ci-pr"} 1`,
		`cache_bazel_writes_total{kind="cas",level="pr",result="ok",role="ci-pr"} 1`,
		`cache_bazel_writes_total{kind="cas",level="pr",result="exists",role="ci-pr"} 1`,
		`cache_bazel_writes_total{kind="cas",level="pr",result="digest_mismatch",role="ci-pr"} 1`,
		`cache_bazel_writes_total{kind="cas",level="",result="forbidden",role="developer"} 1`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("metrics missing %s", want)
		}
	}
}

func TestBazelWithDiskTierKeepsLevelIsolation(t *testing.T) {
	var fastMain, fastPR *store.DiskStore
	e := newTestEnvWith(t, func(root string) (store.Store, store.Store) {
		tier := func(level string) (*store.DiskStore, store.Store) {
			fast, err := store.NewDiskStore(filepath.Join(root, "fast", level), store.WithAccessTracking())
			if err != nil {
				t.Fatal(err)
			}
			backing, err := store.NewDiskStore(filepath.Join(root, "backing", level))
			if err != nil {
				t.Fatal(err)
			}
			return fast, store.NewTieredStore(fast, backing)
		}
		var m, p store.Store
		fastMain, m = tier("main")
		fastPR, p = tier("pr")
		return m, p
	})
	blob := []byte("tiered pr blob")
	url := e.srv.URL + "/cas/" + sum(blob)

	if st, _ := call(t, "PUT", url, basic(e, "ci-pr"), blob); st != 200 {
		t.Fatalf("ci-pr put: %d", st)
	}
	if st, _ := call(t, "GET", url, basic(e, "ci-main"), nil); st != 404 {
		t.Fatalf("ci-main sees ci-pr write through the tier: %d", st)
	}
	key := cache.BazelKey(cache.BazelBlob, sum(blob))
	if ok, _ := fastMain.Has(context.Background(), key); ok {
		t.Fatal("pr write landed in the main fast tier")
	}
	if ok, _ := fastPR.Has(context.Background(), key); !ok {
		t.Fatal("seekable pr write did not fill the pr fast tier")
	}
	if st, got := call(t, "GET", url, basic(e, "ci-pr"), nil); st != 200 || !bytes.Equal(got, blob) {
		t.Fatalf("ci-pr get: %d", st)
	}
}

func TestBazelWriteOverTheCapIsRefused(t *testing.T) {
	e := newTestEnvWith(t, func(root string) (store.Store, store.Store) {
		main, err := store.NewDiskStore(filepath.Join(root, "main"))
		if err != nil {
			t.Fatal(err)
		}
		pr, err := store.NewDiskStore(filepath.Join(root, "pr"), store.WithEvictFirst())
		if err != nil {
			t.Fatal(err)
		}
		store.NewJanitor(100, nil, main, pr).GuardWrites()
		return main, pr
	})
	small, big := []byte("small"), bytes.Repeat([]byte("b"), 200)
	if st, _ := call(t, "PUT", e.srv.URL+"/cas/"+sum(small), basic(e, "ci-main"), small); st != 200 {
		t.Fatalf("write under the cap: %d", st)
	}
	for _, user := range []string{"ci-main", "ci-pr"} {
		if st, _ := call(t, "PUT", e.srv.URL+"/cas/"+sum(big), basic(e, user), big); st != http.StatusForbidden {
			t.Fatalf("%s write over the cap: got %d, want 403", user, st)
		}
	}
	if st, _ := call(t, "GET", e.srv.URL+"/cas/"+sum(small), basic(e, "dev"), nil); st != 200 {
		t.Fatalf("the entry under the cap was lost: %d", st)
	}
}

type fullStore struct{ store.Store }

func (fullStore) Put(context.Context, string, io.Reader, int64) error { return store.ErrFull }

func TestRefusedWriteMetricsPerProtocol(t *testing.T) {
	e := newTestEnvWith(t, func(root string) (store.Store, store.Store) {
		main, err := store.NewDiskStore(filepath.Join(root, "main"))
		if err != nil {
			t.Fatal(err)
		}
		return fullStore{main}, main
	})
	blob := []byte("b")
	if st, _ := call(t, "PUT", e.srv.URL+"/cas/"+sum(blob), basic(e, "ci-main"), blob); st != 403 {
		t.Fatalf("bazel full: %d", st)
	}
	if st, _ := call(t, "PUT", e.srv.URL+"/v1/cache/nxfull", bearer(e, "ci-main"), blob); st != 403 {
		t.Fatalf("nx full: %d", st)
	}
	call(t, "PUT", e.srv.URL+"/v1/cache/nxdup", bearer(e, "ci-pr"), blob)
	if st, _ := call(t, "PUT", e.srv.URL+"/v1/cache/nxdup", bearer(e, "ci-pr"), blob); st != 409 {
		t.Fatalf("nx duplicate: %d", st)
	}

	_, body := call(t, "GET", e.srv.URL+"/metrics", "", nil)
	for _, want := range []string{
		`cache_bazel_writes_total{kind="cas",level="main",result="full",role="ci-main"} 1`,
		`cache_writes_total{level="main",result="error",role="ci-main"} 1`,
		`cache_writes_total{level="pr",result="conflict",role="ci-pr"} 1`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("metrics missing %s", want)
		}
	}
	if strings.Contains(string(body), `cache_bazel_writes_total{kind="cas",level="main",result="error"`) {
		t.Error("a full bazel write was also counted as an error")
	}
}
