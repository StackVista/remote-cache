// Package auth defines the access model (roles, levels, users) and the HTTP
// middleware that resolves a request's Authorization header into a User.
package auth

import (
	"context"
	"net/http"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

// Role names the kind of caller making a request.
type Role string

const (
	RoleCIMain    Role = "ci-main"
	RoleCIPR      Role = "ci-pr"
	RoleDeveloper Role = "developer"
)

func (r Role) Valid() bool {
	switch r {
	case RoleCIMain, RoleCIPR, RoleDeveloper:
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

// ReadLevels returns the levels to consult, in fallback order.
func (r Role) ReadLevels() []Level {
	if r == RoleCIMain {
		return []Level{LevelMain}
	}
	return []Level{LevelMain, LevelPR}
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

// Authenticator parses Authorization headers and resolves users via the
// supplied UserSource. Verification uses bcrypt; failures (including
// missing users) still run a dummy bcrypt comparison to keep latency
// uniform and avoid leaking user existence by timing.
type Authenticator struct {
	users     UserSource
	dummyHash []byte
}

// New builds an Authenticator. It generates a dummy bcrypt hash once so
// missing-user lookups still pay bcrypt CPU time. Generation takes ~200ms
// at DefaultCost; we eat it at startup, not per request.
func New(users UserSource) *Authenticator {
	dummy, err := bcrypt.GenerateFromPassword([]byte("dummy"), bcrypt.DefaultCost)
	if err != nil {
		// bcrypt.GenerateFromPassword only errors on invalid cost; DefaultCost is valid.
		panic("bcrypt dummy hash generation: " + err.Error())
	}
	return &Authenticator{users: users, dummyHash: dummy}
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
	header := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return nil, false
	}
	token := header[len(prefix):]
	idx := strings.IndexByte(token, ':')
	if idx <= 0 || idx == len(token)-1 {
		return nil, false
	}
	username := token[:idx]
	password := []byte(token[idx+1:])

	user, ok := a.users.Lookup(username)
	hash := a.dummyHash
	if ok {
		hash = user.PasswordHash
	}
	// bcrypt regardless of user existence to make timing independent of the
	// users map. Latency leaks at most the bcrypt cost factor, not which
	// usernames are valid.
	if err := bcrypt.CompareHashAndPassword(hash, password); err != nil {
		return nil, false
	}
	if !ok {
		return nil, false
	}
	return user, true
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
