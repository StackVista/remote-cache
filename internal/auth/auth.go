// Package auth defines the access model (roles, levels, users) and the HTTP
// middleware that resolves a request's Authorization header into a User.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/golang-lru/v2/expirable"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/sync/singleflight"
)

// Role names the kind of caller making a request.
type Role string

const (
	RoleCIMain      Role = "ci-main"
	RoleCIMainRead  Role = "ci-main-read"
	RoleCIPR        Role = "ci-pr"
	RoleDeveloper   Role = "developer"
	RoleDeveloperPR Role = "developer-pr"
)

func (r Role) Valid() bool {
	switch r {
	case RoleCIMain, RoleCIMainRead, RoleCIPR, RoleDeveloper, RoleDeveloperPR:
		return true
	}
	return false
}

func (r Role) CanWrite() bool {
	return r == RoleCIMain || r == RoleCIPR
}

// WriteLevel returns the cache level this role writes to, or "" if it cannot write.
func (r Role) WriteLevel() Level {
	switch r {
	case RoleCIMain:
		return LevelMain
	case RoleCIPR:
		return LevelPR
	}
	return ""
}

// ReadLevels returns the levels to consult, in fallback order. Only ci-pr and
// developer-pr read the pr level, which pull requests can write: neither
// main-branch jobs nor developer may depend on it.
func (r Role) ReadLevels() []Level {
	if r == RoleCIPR || r == RoleDeveloperPR {
		return []Level{LevelMain, LevelPR}
	}
	return []Level{LevelMain}
}

// Level identifies one of the two cache namespaces. Levels live next to roles
// because the role-to-level mapping IS the access policy.
type Level string

const (
	LevelMain Level = "main"
	LevelPR   Level = "pr"
)

// User is the resolved principal for an authenticated request.
// PasswordHash holds a bcrypt hash of the user's password.
type User struct {
	Username     string
	PasswordHash []byte
	Role         Role
}

// UserSource is anything that can resolve a username to a User. The config
// package implements this with a hot-reloadable YAML file.
type UserSource interface {
	Lookup(username string) (*User, bool)
}

const (
	// Cost is the only bcrypt cost the users file accepts, so unknown usernames
	// (verified against dummyHash) cost the same as wrong tokens.
	Cost = 12
	// DefaultCacheTTL bounds how long a verified credential stays cached. A
	// changed users file invalidates entries sooner, so this only caps memory
	// residency and how often a token pays bcrypt again.
	DefaultCacheTTL = 5 * time.Minute
	// DefaultCacheSize bounds the cache; only valid credentials enter it.
	DefaultCacheSize = 1024
)

// Authenticator parses Authorization headers and resolves users via the
// supplied UserSource. Successful bcrypt verifications are cached briefly,
// keyed by an HMAC of username, stored hash and presented password. Unknown
// users are verified against a dummy hash so timing does not reveal which
// usernames exist.
type Authenticator struct {
	users    UserSource
	verify   func(hash, password []byte) bool
	cacheKey []byte
	cache    *expirable.LRU[[sha256.Size]byte, struct{}]
	flight   singleflight.Group
}

// Option configures an Authenticator.
type Option func(*Authenticator)

// WithCache sizes the verified-credential cache; ttl <= 0 disables it.
func WithCache(size int, ttl time.Duration) Option {
	return func(a *Authenticator) {
		a.cache = nil
		if ttl > 0 && size > 0 {
			a.cache = expirable.NewLRU[[sha256.Size]byte, struct{}](size, nil, ttl)
		}
	}
}

// WithVerifier replaces the bcrypt comparison.
func WithVerifier(verify func(hash, password []byte) bool) Option {
	return func(a *Authenticator) { a.verify = verify }
}

// New builds an Authenticator.
func New(users UserSource, opts ...Option) *Authenticator {
	a := &Authenticator{
		users: users,
		verify: func(hash, password []byte) bool {
			return bcrypt.CompareHashAndPassword(hash, password) == nil
		},
		cacheKey: make([]byte, sha256.Size),
	}
	if _, err := rand.Read(a.cacheKey); err != nil {
		panic("cache key generation: " + err.Error())
	}
	WithCache(DefaultCacheSize, DefaultCacheTTL)(a)
	for _, o := range opts {
		o(a)
	}
	return a
}

// dummyHash is a cost-Cost bcrypt hash of a discarded random value.
var dummyHash = []byte("$2a$12$gD9c/sCoZjZSxHsPl3hjTeiW753jYCow/GREo0o5ugsZxsVkviDwi")

// credentialKey is HMAC-SHA256 over the length-prefixed username, stored hash
// and presented password. A changed hash yields a different key, so reloading
// the users file invalidates stale entries without a flush.
func (a *Authenticator) credentialKey(username string, hash, password []byte) [sha256.Size]byte {
	m := hmac.New(sha256.New, a.cacheKey)
	var n [8]byte
	for _, part := range [][]byte{[]byte(username), hash, password} {
		binary.BigEndian.PutUint64(n[:], uint64(len(part)))
		m.Write(n[:])
		m.Write(part)
	}
	var key [sha256.Size]byte
	m.Sum(key[:0])
	return key
}

type ctxKey struct{ name string }

var stateCtxKey = ctxKey{"reqState"}

// reqState is a mutable per-request struct attached to the context by the
// outer observe middleware so the auth middleware can publish the resolved
// user to the observer after the handler returns.
type reqState struct {
	user *User
}

// WithReqState attaches a fresh reqState to ctx. The caller (the server's
// observability middleware) reads the populated state after the handler
// chain completes.
func WithReqState(ctx context.Context) context.Context {
	return context.WithValue(ctx, stateCtxKey, &reqState{})
}

func reqStateFromContext(ctx context.Context) *reqState {
	st, _ := ctx.Value(stateCtxKey).(*reqState)
	return st
}

// UserFromContext returns the authenticated user, if any.
func UserFromContext(ctx context.Context) (*User, bool) {
	if st := reqStateFromContext(ctx); st != nil && st.user != nil {
		return st.user, true
	}
	return nil, false
}

// RequireAuth resolves the Authorization header into a User and stores it in
// the request context. Missing/malformed/unknown/wrong-secret → 401.
func (a *Authenticator) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := a.authenticate(r)
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if st := reqStateFromContext(r.Context()); st != nil {
			st.user = user
		}
		next.ServeHTTP(w, r)
	})
}

func (a *Authenticator) authenticate(r *http.Request) (*User, bool) {
	token, ok := credentials(r.Header.Get("Authorization"))
	if !ok {
		return nil, false
	}
	idx := strings.IndexByte(token, ':')
	if idx <= 0 || idx == len(token)-1 {
		return nil, false
	}
	username := token[:idx]
	password := []byte(token[idx+1:])

	user, ok := a.users.Lookup(username)
	if !ok {
		a.verify(dummyHash, password)
		return nil, false
	}
	if !a.verifyCached(user, password) {
		return nil, false
	}
	return user, true
}

func (a *Authenticator) verifyCached(user *User, password []byte) bool {
	if a.cache == nil {
		return a.verify(user.PasswordHash, password)
	}
	key := a.credentialKey(user.Username, user.PasswordHash, password)
	if _, hit := a.cache.Get(key); hit {
		return true
	}
	// Concurrent requests with the same credential share one verification.
	v, _, _ := a.flight.Do(string(key[:]), func() (any, error) {
		ok := a.verify(user.PasswordHash, password)
		if ok {
			a.cache.Add(key, struct{}{})
		}
		return ok, nil
	})
	return v.(bool)
}

// credentials extracts "username:secret" from either `Bearer username:secret`
// or `Basic base64(username:secret)`. Bazel-style clients, sbt among them,
// can only send Basic.
func credentials(header string) (string, bool) {
	scheme, value, found := strings.Cut(header, " ")
	if !found {
		return "", false
	}
	switch {
	case strings.EqualFold(scheme, "Bearer"):
		return value, true
	case strings.EqualFold(scheme, "Basic"):
		raw, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return "", false
		}
		return string(raw), true
	}
	return "", false
}

// StaticUsers is a UserSource backed by an in-memory map. Useful for tests
// and for adapting any custom source — production uses config.Watcher.
type StaticUsers struct {
	users map[string]*User
}

func NewStaticUsers(users map[string]*User) *StaticUsers {
	return &StaticUsers{users: users}
}

func (s *StaticUsers) Lookup(name string) (*User, bool) {
	u, ok := s.users[name]
	return u, ok
}
