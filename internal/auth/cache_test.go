package auth_test

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"remote-cache/internal/auth"
)

type mutableUsers struct {
	mu    sync.Mutex
	users map[string]*auth.User
}

func (m *mutableUsers) Lookup(name string) (*auth.User, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[name]
	return u, ok
}

func (m *mutableUsers) set(users map[string]*auth.User) {
	m.mu.Lock()
	m.users = users
	m.mu.Unlock()
}

type countingVerifier struct {
	calls atomic.Int64
	delay time.Duration
}

func (c *countingVerifier) verify(hash, password []byte) bool {
	c.calls.Add(1)
	time.Sleep(c.delay)
	return bcrypt.CompareHashAndPassword(hash, password) == nil
}

func request(a *auth.Authenticator, header string) int {
	h := a.RequireAuth(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequest("GET", "/x", nil)
	req = req.WithContext(auth.WithReqState(req.Context()))
	req.Header.Set("Authorization", header)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w.Code
}

func users(t *testing.T, name, pw string) map[string]*auth.User {
	return map[string]*auth.User{name: {Username: name, PasswordHash: mustHash(t, pw), Role: auth.RoleDeveloper}}
}

func TestCacheHitSkipsBcrypt(t *testing.T) {
	v := &countingVerifier{}
	a := auth.New(auth.NewStaticUsers(users(t, "alice", "s1")), auth.WithVerifier(v.verify))
	for i := 0; i < 5; i++ {
		if got := request(a, "Bearer alice:s1"); got != 200 {
			t.Fatalf("got %d", got)
		}
	}
	if n := v.calls.Load(); n != 1 {
		t.Fatalf("verifier called %d times, want 1", n)
	}
	if got := request(a, "Basic "+b64("alice:s1")); got != 200 || v.calls.Load() != 1 {
		t.Fatalf("Basic should share the entry: status %d, calls %d", got, v.calls.Load())
	}
}

func TestWrongPasswordNotCached(t *testing.T) {
	v := &countingVerifier{}
	a := auth.New(auth.NewStaticUsers(users(t, "alice", "s1")), auth.WithVerifier(v.verify))
	for i := 0; i < 3; i++ {
		if got := request(a, "Bearer alice:WRONG"); got != 401 {
			t.Fatalf("got %d", got)
		}
	}
	if n := v.calls.Load(); n != 3 {
		t.Fatalf("verifier called %d times, want 3", n)
	}
	if got := request(a, "Bearer alice:s1"); got != 200 {
		t.Fatalf("correct password rejected after failures: %d", got)
	}
}

func TestUnknownUserPaysBcryptEveryTime(t *testing.T) {
	v := &countingVerifier{}
	a := auth.New(auth.NewStaticUsers(users(t, "alice", "s1")), auth.WithVerifier(v.verify))
	for i := 0; i < 3; i++ {
		if got := request(a, "Bearer ghost:s1"); got != 401 {
			t.Fatalf("got %d", got)
		}
	}
	if n := v.calls.Load(); n != 3 {
		t.Fatalf("verifier called %d times, want 3", n)
	}
}

func TestHashChangeInvalidatesCache(t *testing.T) {
	v := &countingVerifier{}
	src := &mutableUsers{users: users(t, "alice", "s1")}
	a := auth.New(src, auth.WithVerifier(v.verify))
	if got := request(a, "Bearer alice:s1"); got != 200 {
		t.Fatalf("got %d", got)
	}
	src.set(users(t, "alice", "s2"))
	if got := request(a, "Bearer alice:s1"); got != 401 {
		t.Fatalf("old password accepted after hash change: %d", got)
	}
	if got := request(a, "Bearer alice:s2"); got != 200 {
		t.Fatalf("new password rejected: %d", got)
	}
}

func TestRemovedUserRejectedDespiteCache(t *testing.T) {
	src := &mutableUsers{users: users(t, "alice", "s1")}
	a := auth.New(src)
	if got := request(a, "Bearer alice:s1"); got != 200 {
		t.Fatalf("got %d", got)
	}
	src.set(map[string]*auth.User{})
	if got := request(a, "Bearer alice:s1"); got != 401 {
		t.Fatalf("removed user authenticated from cache: %d", got)
	}
}

func TestRoleChangeAppliesWithCachedCredential(t *testing.T) {
	src := &mutableUsers{users: users(t, "alice", "s1")}
	a := auth.New(src)
	handler := a.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, _ := auth.UserFromContext(r.Context())
		w.Header().Set("X-Role", string(u.Role))
	}))
	get := func() string {
		req := httptest.NewRequest("GET", "/x", nil)
		req = req.WithContext(auth.WithReqState(req.Context()))
		req.Header.Set("Authorization", "Bearer alice:s1")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w.Header().Get("X-Role")
	}
	if got := get(); got != string(auth.RoleDeveloper) {
		t.Fatalf("got %q", got)
	}
	changed := src.users["alice"]
	src.set(map[string]*auth.User{"alice": {Username: "alice", PasswordHash: changed.PasswordHash, Role: auth.RoleCIMain}})
	if got := get(); got != string(auth.RoleCIMain) {
		t.Fatalf("stale role %q", got)
	}
}

func TestCacheTTLExpiry(t *testing.T) {
	v := &countingVerifier{}
	a := auth.New(auth.NewStaticUsers(users(t, "alice", "s1")), auth.WithVerifier(v.verify), auth.WithCache(8, 50*time.Millisecond))
	request(a, "Bearer alice:s1")
	request(a, "Bearer alice:s1")
	if n := v.calls.Load(); n != 1 {
		t.Fatalf("calls before expiry: %d", n)
	}
	deadline := time.Now().Add(5 * time.Second)
	for v.calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		if got := request(a, "Bearer alice:s1"); got != 200 {
			t.Fatalf("got %d", got)
		}
	}
	if n := v.calls.Load(); n != 2 {
		t.Fatalf("calls after expiry: %d, want 2", n)
	}
}

func TestCacheDisabled(t *testing.T) {
	v := &countingVerifier{}
	a := auth.New(auth.NewStaticUsers(users(t, "alice", "s1")), auth.WithVerifier(v.verify), auth.WithCache(0, 0))
	request(a, "Bearer alice:s1")
	request(a, "Bearer alice:s1")
	if n := v.calls.Load(); n != 2 {
		t.Fatalf("calls: %d, want 2", n)
	}
}

func TestCredentialsDoNotCollide(t *testing.T) {
	v := &countingVerifier{}
	src := auth.NewStaticUsers(map[string]*auth.User{
		"ab": {Username: "ab", PasswordHash: mustHash(t, "c:d"), Role: auth.RoleDeveloper},
		"a":  {Username: "a", PasswordHash: mustHash(t, "bc:d"), Role: auth.RoleDeveloper},
	})
	a := auth.New(src, auth.WithVerifier(v.verify))
	if request(a, "Bearer ab:c:d") != 200 || request(a, "Bearer a:bc:d") != 200 {
		t.Fatal("both users should authenticate")
	}
	if request(a, "Bearer a:b:c:d") != 401 {
		t.Fatal("shifted boundary must not hit another entry")
	}
}

func TestConcurrentBurstVerifiesOnce(t *testing.T) {
	v := &countingVerifier{delay: 200 * time.Millisecond}
	a := auth.New(auth.NewStaticUsers(users(t, "alice", "s1")), auth.WithVerifier(v.verify))
	const n = 50
	var wg sync.WaitGroup
	var bad atomic.Int64
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if request(a, "Bearer alice:s1") != 200 {
				bad.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("%d requests failed", bad.Load())
	}
	if c := v.calls.Load(); c != 1 {
		t.Fatalf("verifier called %d times for %d concurrent requests, want 1", c, n)
	}
}

func TestConcurrentWrongAndCorrectDoNotShare(t *testing.T) {
	v := &countingVerifier{delay: 100 * time.Millisecond}
	a := auth.New(auth.NewStaticUsers(users(t, "alice", "s1")), auth.WithVerifier(v.verify))
	var wg sync.WaitGroup
	var bad atomic.Int64
	start := make(chan struct{})
	for i := 0; i < 40; i++ {
		header, want := "Bearer alice:s1", 200
		if i%2 == 1 {
			header, want = "Bearer alice:WRONG", 401
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if request(a, header) != want {
				bad.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("%d requests got the other credential's result", bad.Load())
	}
}

func benchAuth(b *testing.B, opts ...auth.Option) {
	h, err := bcrypt.GenerateFromPassword([]byte("tok"), auth.Cost)
	if err != nil {
		b.Fatal(err)
	}
	a := auth.New(auth.NewStaticUsers(map[string]*auth.User{"ci": {Username: "ci", PasswordHash: h, Role: auth.RoleCIMain}}), opts...)
	handler := a.RequireAuth(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	serve := func() {
		req := httptest.NewRequest("GET", "/x", nil)
		req.Header.Set("Authorization", "Bearer ci:tok")
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}
	serve()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		serve()
	}
}

func BenchmarkAuthenticateCached(b *testing.B)   { benchAuth(b) }
func BenchmarkAuthenticateUncached(b *testing.B) { benchAuth(b, auth.WithCache(0, 0)) }
