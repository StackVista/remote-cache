package server_test

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"cache-nx/internal/auth"
	"cache-nx/internal/cache"
	"cache-nx/internal/metrics"
	"cache-nx/internal/server"
	"cache-nx/internal/store"
)

func mustHash(t *testing.T, pw string) []byte {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

type testEnv struct {
	srv     *httptest.Server
	secrets map[string]string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()

	root := t.TempDir()
	main, err := store.NewDiskStore(filepath.Join(root, "main"))
	if err != nil {
		t.Fatal(err)
	}
	pr, err := store.NewDiskStore(filepath.Join(root, "pr"))
	if err != nil {
		t.Fatal(err)
	}
	c := cache.New(main, pr)

	secrets := map[string]string{
		"ci-main": "s-main",
		"ci-pr":   "s-pr",
		"dev":     "s-dev",
	}
	src := auth.NewStaticUsers(map[string]*auth.User{
		"ci-main": {Username: "ci-main", PasswordHash: mustHash(t, secrets["ci-main"]), Role: auth.RoleCIMain},
		"ci-pr":   {Username: "ci-pr", PasswordHash: mustHash(t, secrets["ci-pr"]), Role: auth.RoleCIPR},
		"dev":     {Username: "dev", PasswordHash: mustHash(t, secrets["dev"]), Role: auth.RoleDeveloper},
	})

	a := auth.New(src)
	m := metrics.New()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	srv := httptest.NewServer(server.New(c, a, m, log))
	t.Cleanup(srv.Close)
	return &testEnv{srv: srv, secrets: secrets}
}

func (e *testEnv) tokenFor(username string) string {
	return username + ":" + e.secrets[username]
}

func do(t *testing.T, method, url, token string, body []byte) *http.Response {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.ContentLength = int64(len(body))
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestHealth(t *testing.T) {
	e := newTestEnv(t)
	resp, err := http.Get(e.srv.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status: %d", resp.StatusCode)
	}
}

func TestMetricsEndpoint(t *testing.T) {
	e := newTestEnv(t)
	resp, err := http.Get(e.srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status: %d", resp.StatusCode)
	}
}

func TestAuthMissingAndBad(t *testing.T) {
	e := newTestEnv(t)
	url := e.srv.URL + "/v1/cache/abcdef"
	for _, tc := range []struct {
		name  string
		token string
	}{
		{"no header", ""},
		{"no colon", "ci-main"},
		{"empty secret", "ci-main:"},
		{"empty user", ":secret"},
		{"unknown user", "ghost:nope"},
		{"wrong secret", "ci-main:wrong"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := do(t, "GET", url, tc.token, nil)
			defer resp.Body.Close()
			if resp.StatusCode != 401 {
				t.Fatalf("status: got %d, want 401", resp.StatusCode)
			}
		})
	}
}

func TestPutGetCIMain(t *testing.T) {
	e := newTestEnv(t)
	body := []byte("nx-tar-bytes")
	url := e.srv.URL + "/v1/cache/abcdef123"

	resp := do(t, "PUT", url, e.tokenFor("ci-main"), body)
	if resp.StatusCode != 200 {
		t.Fatalf("put: %d", resp.StatusCode)
	}
	resp.Body.Close()

	resp = do(t, "PUT", url, e.tokenFor("ci-main"), body)
	if resp.StatusCode != 409 {
		t.Fatalf("put conflict: got %d, want 409", resp.StatusCode)
	}
	resp.Body.Close()

	resp = do(t, "HEAD", url, e.tokenFor("ci-main"), nil)
	if resp.StatusCode != 200 {
		t.Fatalf("head: %d", resp.StatusCode)
	}
	resp.Body.Close()

	resp = do(t, "GET", url, e.tokenFor("ci-main"), nil)
	if resp.StatusCode != 200 {
		t.Fatalf("get: %d", resp.StatusCode)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(got, body) {
		t.Fatalf("body mismatch: %q", got)
	}
}

func TestDeveloperReadOnly(t *testing.T) {
	e := newTestEnv(t)
	url := e.srv.URL + "/v1/cache/devkey"
	resp := do(t, "PUT", url, e.tokenFor("dev"), []byte("nope"))
	defer resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("dev PUT: got %d, want 403", resp.StatusCode)
	}
}

func TestReadFallbackMainThenPR(t *testing.T) {
	e := newTestEnv(t)

	prURL := e.srv.URL + "/v1/cache/prhash"
	if resp := do(t, "PUT", prURL, e.tokenFor("ci-pr"), []byte("pr-bytes")); resp.StatusCode != 200 {
		t.Fatalf("ci-pr PUT: %d", resp.StatusCode)
	}
	mainURL := e.srv.URL + "/v1/cache/mainhash"
	if resp := do(t, "PUT", mainURL, e.tokenFor("ci-main"), []byte("main-bytes")); resp.StatusCode != 200 {
		t.Fatalf("ci-main PUT: %d", resp.StatusCode)
	}

	for _, hash := range []string{"mainhash", "prhash"} {
		resp := do(t, "GET", e.srv.URL+"/v1/cache/"+hash, e.tokenFor("dev"), nil)
		if resp.StatusCode != 200 {
			t.Fatalf("dev GET %s: got %d, want 200", hash, resp.StatusCode)
		}
		resp.Body.Close()
		resp = do(t, "HEAD", e.srv.URL+"/v1/cache/"+hash, e.tokenFor("dev"), nil)
		if resp.StatusCode != 200 {
			t.Fatalf("dev HEAD %s: got %d, want 200", hash, resp.StatusCode)
		}
		resp.Body.Close()
	}

	resp := do(t, "GET", prURL, e.tokenFor("ci-main"), nil)
	if resp.StatusCode != 404 {
		t.Fatalf("ci-main GET pr: got %d, want 404", resp.StatusCode)
	}
	resp.Body.Close()
	resp = do(t, "HEAD", prURL, e.tokenFor("ci-main"), nil)
	if resp.StatusCode != 404 {
		t.Fatalf("ci-main HEAD pr: got %d, want 404", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestGetMissing(t *testing.T) {
	e := newTestEnv(t)
	resp := do(t, "GET", e.srv.URL+"/v1/cache/missing", e.tokenFor("dev"), nil)
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("status: %d", resp.StatusCode)
	}
}

func TestPutRequiresContentLength(t *testing.T) {
	e := newTestEnv(t)
	req, _ := http.NewRequest("PUT", e.srv.URL+"/v1/cache/abcdef", strings.NewReader(""))
	req.Header.Set("Authorization", "Bearer "+e.tokenFor("ci-main"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 411 {
		t.Fatalf("status: got %d, want 411", resp.StatusCode)
	}
}

func TestInvalidHash(t *testing.T) {
	e := newTestEnv(t)
	resp := do(t, "GET", e.srv.URL+"/v1/cache/has%2Fslash", e.tokenFor("dev"), nil)
	defer resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatalf("status: got %d, want 400", resp.StatusCode)
	}
}
