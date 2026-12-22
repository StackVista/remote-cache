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
	"time"

	"golang.org/x/crypto/bcrypt"

	"remote-cache/internal/auth"
	"remote-cache/internal/cache"
	"remote-cache/internal/metrics"
	"remote-cache/internal/server"
	"remote-cache/internal/store"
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
	client  *http.Client
	secrets map[string]string
	root    string
}

func newTestEnv(t *testing.T, opts ...setupOpt) *testEnv {
	t.Helper()
	return newTestEnvWith(t, func(root string) (store.Store, store.Store) {
		main, err := store.NewDiskStore(filepath.Join(root, "main"))
		if err != nil {
			t.Fatal(err)
		}
		pr, err := store.NewDiskStore(filepath.Join(root, "pr"))
		if err != nil {
			t.Fatal(err)
		}
		return main, pr
	}, opts...)
}

func newTestEnvWith(t *testing.T, mk func(root string) (store.Store, store.Store), opts ...setupOpt) *testEnv {
	t.Helper()

	root := t.TempDir()
	main, pr := mk(root)
	c := cache.New(main, pr)

	secrets := map[string]string{
		"ci-main": "s-main",
		"ci-read": "s-read",
		"ci-pr":   "s-pr",
		"dev":     "s-dev",
		"dev-pr":  "s-dev-pr",
	}
	src := auth.NewStaticUsers(map[string]*auth.User{
		"ci-main": {Username: "ci-main", PasswordHash: mustHash(t, secrets["ci-main"]), Role: auth.RoleCIMain},
		"ci-read": {Username: "ci-read", PasswordHash: mustHash(t, secrets["ci-read"]), Role: auth.RoleCIMainRead},
		"ci-pr":   {Username: "ci-pr", PasswordHash: mustHash(t, secrets["ci-pr"]), Role: auth.RoleCIPR},
		"dev":     {Username: "dev", PasswordHash: mustHash(t, secrets["dev"]), Role: auth.RoleDeveloper},
		"dev-pr":  {Username: "dev-pr", PasswordHash: mustHash(t, secrets["dev-pr"]), Role: auth.RoleDeveloperPR},
	})

	a := auth.New(src)
	m := metrics.New()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	su := newSetup(t, opts)
	srv := httptest.NewUnstartedServer(server.New(c, a, m, log, su.limits, su.spool))
	if su.h2 {
		srv.EnableHTTP2 = true
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	return &testEnv{srv: srv, client: srv.Client(), secrets: secrets, root: root}
}

type setup struct {
	limits server.Limits
	spool  string
	h2     bool
}

type setupOpt func(*setup)

func newSetup(t *testing.T, opts []setupOpt) setup {
	su := setup{limits: server.DefaultLimits(), spool: t.TempDir()}
	for _, o := range opts {
		o(&su)
	}
	return su
}

func bodyLimits(blob, ac int64) setupOpt {
	return func(s *setup) {
		s.limits.MaxBlobBytes, s.limits.MaxActionResultBytes, s.limits.MaxNxBytes = blob, ac, blob
	}
}

func spoolBytes(total, perUser int64) setupOpt {
	return func(s *setup) {
		s.limits.Upload.MaxSpoolBytes, s.limits.Upload.MaxSpoolBytesPerUser = total, perUser
		s.limits.MaxNxBytes = min(s.limits.MaxNxBytes, perUser)
	}
}

func idleTimeout(d time.Duration) setupOpt {
	return func(s *setup) { s.limits.Upload.IdleTimeout = d }
}

func maxDuration(d time.Duration) setupOpt {
	return func(s *setup) { s.limits.Upload.MaxDuration = d }
}

func http2() setupOpt { return func(s *setup) { s.h2 = true } }

func spoolDir(dir string) setupOpt { return func(s *setup) { s.spool = dir } }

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
	for _, user := range []string{"dev", "dev-pr"} {
		resp := do(t, "PUT", url, e.tokenFor(user), []byte("nope"))
		resp.Body.Close()
		if resp.StatusCode != 403 {
			t.Fatalf("%s PUT: got %d, want 403", user, resp.StatusCode)
		}
	}
	resp := do(t, "GET", url, e.tokenFor("ci-pr"), nil)
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("a refused PUT was stored: %d", resp.StatusCode)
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

	for _, reader := range []string{"dev", "dev-pr", "ci-pr"} {
		for _, hash := range []string{"mainhash", "prhash"} {
			want := 200
			if reader == "dev" && hash == "prhash" {
				want = 404
			}
			for _, method := range []string{"GET", "HEAD"} {
				resp := do(t, method, e.srv.URL+"/v1/cache/"+hash, e.tokenFor(reader), nil)
				if resp.StatusCode != want {
					t.Fatalf("%s %s %s: got %d, want %d", reader, method, hash, resp.StatusCode, want)
				}
				resp.Body.Close()
			}
		}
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
