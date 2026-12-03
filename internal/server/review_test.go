package server_test

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"log/slog"
	"remote-cache/internal/auth"
	"remote-cache/internal/cache"
	"remote-cache/internal/server"
	"remote-cache/internal/store"
	"remote-cache/internal/testutil/s3fake"

	"golang.org/x/crypto/bcrypt"
	"remote-cache/internal/metrics"
)

func s3Handler(t *testing.T, tiered bool) (http.Handler, *s3fake.Fake) {
	t.Helper()
	fake, client := s3fake.Start(t)
	var m store.Store = store.NewS3Store(client, "example-cache", "main/")
	var p store.Store = store.NewS3Store(client, "example-cache", "pr/")
	if tiered {
		f, _ := store.NewDiskStore(t.TempDir(), store.WithAccessTracking())
		g, _ := store.NewDiskStore(t.TempDir(), store.WithAccessTracking())
		m = store.NewTieredStore(f, m, store.WithCacheable(cache.Immutable))
		p = store.NewTieredStore(g, p, store.WithCacheable(cache.Immutable))
	}
	hashed, _ := bcrypt.GenerateFromPassword([]byte("s:ecret"), bcrypt.MinCost)
	users := auth.NewStaticUsers(map[string]*auth.User{
		"main": {Username: "main", PasswordHash: hashed, Role: auth.RoleCIMain},
		"pr":   {Username: "pr", PasswordHash: hashed, Role: auth.RoleCIPR},
		"dev":  {Username: "dev", PasswordHash: hashed, Role: auth.RoleDeveloper},
	})
	h := server.New(cache.New(m, p), auth.New(users), metrics.New(), slog.New(slog.NewTextHandler(io.Discard, nil)), server.DefaultLimits(), t.TempDir())
	return h, fake
}

func TestS3BackendServesACCASAndNx(t *testing.T) {
	for _, tiered := range []bool{false, true} {
		h, fake := s3Handler(t, tiered)
		ac, cas := "/ac/"+sha("action"), "/cas/"+sha("blob")

		for _, role := range []string{"main", "pr"} {
			if w := recorderCall(h, "PUT", ac, role, strings.NewReader("result-"+role), false); w.Code != 200 {
				t.Fatalf("tier=%v %s /ac PUT: %d", tiered, role, w.Code)
			}
			if w := recorderCall(h, "PUT", ac, role, strings.NewReader("again-"+role), false); w.Code != 200 {
				t.Fatalf("tier=%v %s /ac replace: %d", tiered, role, w.Code)
			}
		}
		if got := recorderCall(h, "GET", ac, "main", nil, false).Body.String(); got != "again-main" {
			t.Fatalf("main reads %q", got)
		}
		if got := recorderCall(h, "GET", ac, "dev", nil, false).Body.String(); got != "again-main" {
			t.Fatalf("developer must prefer main: %q", got)
		}

		for i := 0; i < 2; i++ {
			if w := recorderCall(h, "PUT", cas, "pr", strings.NewReader("blob"), false); w.Code != 200 {
				t.Fatalf("tier=%v /cas PUT #%d: %d", tiered, i, w.Code)
			}
		}
		if w := recorderCall(h, "HEAD", cas, "main", nil, false); w.Code != 404 {
			t.Fatalf("pr blob visible to main: %d", w.Code)
		}
		if w := recorderCall(h, "GET", cas, "dev", nil, false); w.Code != 404 {
			t.Fatalf("developer read a pr blob: %d", w.Code)
		}
		if w := recorderCall(h, "GET", cas, "pr", nil, false); w.Code != 200 || w.Body.String() != "blob" {
			t.Fatalf("ci-pr cas get: %d", w.Code)
		}

		nx := "/v1/cache/abcdef123"
		put := func() int {
			r := httptest.NewRequest("PUT", nx, strings.NewReader("nx-bytes"))
			r.ContentLength = 8
			r.Header.Set("Authorization", "Bearer main:s:ecret")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			return w.Code
		}
		if c := put(); c != 200 {
			t.Fatalf("tier=%v nx put: %d", tiered, c)
		}
		if c := put(); c != 409 {
			t.Fatalf("tier=%v nx re-put: %d, want 409", tiered, c)
		}
		r := httptest.NewRequest("GET", nx, nil)
		r.Header.Set("Authorization", "Bearer main:s:ecret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 || w.Body.String() != "nx-bytes" {
			t.Fatalf("tier=%v nx get: %d", tiered, w.Code)
		}
		var conditional, unconditional int
		for _, p := range fake.Puts() {
			if strings.Contains(p.Key, "/bazel/action/") {
				if p.IfNoneMatch != "" {
					t.Errorf("action result PUT sent If-None-Match %q", p.IfNoneMatch)
				}
				unconditional++
			} else if p.IfNoneMatch == "*" {
				conditional++
			}
		}
		if unconditional != 4 || conditional == 0 {
			t.Errorf("tier=%v: %d unconditional AC PUTs, %d conditional others", tiered, unconditional, conditional)
		}
	}
}

func TestTrickleDoesNotStarveOtherRole(t *testing.T) {
	spool := t.TempDir()
	h := recorderHandler(t, spool,
		spoolBytes(250, 100),
		idleTimeout(time.Second))
	ts := httptest.NewServer(h)
	defer ts.Close()

	pr, pw := io.Pipe()
	defer pw.Close()
	req, _ := http.NewRequest("PUT", ts.URL+"/cas/"+sha("trickle"), pr)
	req.SetBasicAuth("pr", "s:ecret")
	done := make(chan struct{})
	go func() {
		defer close(done)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	_, _ = pw.Write([]byte("x"))
	time.Sleep(300 * time.Millisecond)

	second, _ := http.NewRequest("PUT", ts.URL+"/cas/"+sha("trickle2"), strings.NewReader("y"))
	second.ContentLength = -1
	second.SetBasicAuth("pr", "s:ecret")
	resp, err := http.DefaultClient.Do(second)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 503 {
		t.Fatalf("a second max-size reservation by the same user got %d, want 503", resp.StatusCode)
	}

	for i := 0; i < 2; i++ {
		body := "main-upload"
		mainReq, _ := http.NewRequest("PUT", ts.URL+"/cas/"+sha(body), strings.NewReader(body))
		mainReq.ContentLength = -1
		mainReq.SetBasicAuth("main", "s:ecret")
		resp, err = http.DefaultClient.Do(mainReq)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("ci-main upload #%d starved by a trickling ci-pr upload: %d", i, resp.StatusCode)
		}
	}
	pw.Close()
	<-done
}

func TestTrickleEndsAtMaxDuration(t *testing.T) {
	spool := t.TempDir()
	h := recorderHandler(t, spool, idleTimeout(time.Second), maxDuration(300*time.Millisecond))
	ts := httptest.NewServer(h)
	defer ts.Close()

	pr, pw := io.Pipe()
	defer pw.Close()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
				if _, err := pw.Write([]byte("x")); err != nil {
					return
				}
			}
		}
	}()
	req, _ := http.NewRequest("PUT", ts.URL+"/cas/"+sha("trickle"), pr)
	req.SetBasicAuth("pr", "s:ecret")
	resp := doWithin(t, req, 3*time.Second)
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("a steadily trickling upload got %d, want 408 at the maximum duration", resp.StatusCode)
	}
}

func TestReadonlyDrainLeavesKeepAliveConnectionUsable(t *testing.T) {
	h := recorderHandler(t, t.TempDir(), idleTimeout(150*time.Millisecond))
	var conns atomic.Int64
	ts := httptest.NewUnstartedServer(h)
	ts.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	ts.Start()
	defer ts.Close()
	tr := &http.Transport{MaxIdleConnsPerHost: 1}
	defer tr.CloseIdleConnections()
	cl := &http.Client{Transport: tr}

	req, _ := http.NewRequest("PUT", ts.URL+"/ac/"+sha("action"), strings.NewReader("no"))
	req.SetBasicAuth("dev", "s:ecret")
	r, err := cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, r.Body)
	r.Body.Close()
	if r.StatusCode != 403 {
		t.Fatalf("developer put: %d", r.StatusCode)
	}
	time.Sleep(300 * time.Millisecond)

	reused := false
	trace := &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { reused = i.Reused }}
	req, _ = http.NewRequest("GET", ts.URL+"/health", nil)
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
	r, err = cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if !reused || conns.Load() != 1 {
		t.Fatalf("connection was poisoned by the read deadline: reused=%v connections=%d", reused, conns.Load())
	}
}
