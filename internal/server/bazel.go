package server

import (
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"remote-cache/internal/auth"
	"remote-cache/internal/cache"
	"remote-cache/internal/upload"
)

// bazelKind pairs a URL path segment of the Bazel protocol, which is also the
// metrics label, with the storage kind it maps to.
type bazelKind struct {
	route   string
	storage cache.BazelKind
}

var (
	kindAC  = bazelKind{"ac", cache.BazelAction}
	kindCAS = bazelKind{"cas", cache.BazelBlob}
)

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Limits bound Bazel request bodies and the uploads staging them.
type Limits struct {
	MaxNxBytes           int64
	MaxBlobBytes         int64
	MaxActionResultBytes int64
	Upload               upload.Limits
}

func DefaultLimits() Limits {
	const spool = 1 << 30
	return Limits{
		MaxNxBytes:           512 << 20,
		MaxBlobBytes:         512 << 20,
		MaxActionResultBytes: 4 << 20,
		Upload: upload.Limits{
			MaxSpoolBytes:        spool,
			MaxSpoolBytesPerUser: spool / 2,
			IdleTimeout:          30 * time.Second,
			MaxDuration:          10 * time.Minute,
		},
	}
}

// Validate reports limits the server cannot run with: every field must be
// positive and max(MaxBlobBytes, MaxActionResultBytes) <= MaxSpoolBytesPerUser <= MaxSpoolBytes.
func (l Limits) Validate() error {
	u := l.Upload
	if l.MaxNxBytes <= 0 || l.MaxBlobBytes <= 0 || l.MaxActionResultBytes <= 0 || u.MaxSpoolBytes <= 0 || u.MaxSpoolBytesPerUser <= 0 || u.IdleTimeout <= 0 || u.MaxDuration <= 0 {
		return fmt.Errorf("every limit must be positive: %+v", l)
	}
	if largest := max(l.MaxNxBytes, l.MaxBlobBytes, l.MaxActionResultBytes); u.MaxSpoolBytesPerUser < largest || u.MaxSpoolBytes < u.MaxSpoolBytesPerUser {
		return fmt.Errorf("spool limits must satisfy max(nx, blob, action result) <= per user <= total, got %d <= %d <= %d", largest, u.MaxSpoolBytesPerUser, u.MaxSpoolBytes)
	}
	return nil
}

// registerBazel serves the Bazel remote-cache HTTP/1.1 API (bazel-remote
// compatible): /ac holds opaque ActionResult bytes, /cas holds blobs keyed by
// their SHA-256. Entries live in the cache's bazel namespace, apart from Nx
// ones, and every call goes through the same role-aware cache.
func (s *Server) registerBazel(mux *http.ServeMux) {
	for _, kind := range []bazelKind{kindAC, kindCAS} {
		mux.Handle("GET /"+kind.route+"/{hash}", s.auth.RequireAuth(s.bazelGet(kind)))
		mux.Handle("HEAD /"+kind.route+"/{hash}", s.auth.RequireAuth(s.bazelHead(kind)))
		mux.Handle("PUT /"+kind.route+"/{hash}", s.auth.RequireAuth(s.bazelPut(kind)))
	}
}

func (s *Server) bazelAccess(kind bazelKind) *cache.Access {
	if kind == kindAC {
		return s.ac
	}
	return s.cas
}

func bazelKey(w http.ResponseWriter, r *http.Request, kind bazelKind) (string, bool) {
	hash := r.PathValue("hash")
	if !sha256Pattern.MatchString(hash) {
		http.Error(w, "invalid hash: want 64 lowercase hex characters (sha256)", http.StatusBadRequest)
		return "", false
	}
	return cache.BazelKey(kind.storage, hash), true
}

func (s *Server) bazelGet(kind bazelKind) http.Handler {
	acc := s.bazelAccess(kind)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if key, ok := bazelKey(w, r, kind); ok {
			s.serveGet(w, r, acc, key)
		}
	})
}

func (s *Server) bazelHead(kind bazelKind) http.Handler {
	acc := s.bazelAccess(kind)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if key, ok := bazelKey(w, r, kind); ok {
			s.serveHead(w, r, acc, key)
		}
	})
}

// bazelPut stages the body (clients may omit Content-Length), verifies the
// digest for /cas, then stores it. Existing /cas content answers 200: Bazel
// clients upload concurrently and treat any non-2xx as a failure. An /ac PUT
// replaces the entry within the caller's own level.
func (s *Server) bazelPut(kind bazelKind) http.Handler {
	acc := s.bazelAccess(kind)
	limit := s.limits.MaxBlobBytes
	if kind == kindAC {
		limit = s.limits.MaxActionResultBytes
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := bazelKey(w, r, kind)
		if !ok {
			return
		}
		user, _ := auth.UserFromContext(r.Context())
		if !user.Role.CanWrite() {
			s.stager.Drain(w, r, limit)
			acc.Refuse(user.Role, cache.Forbidden)
			http.Error(w, "role is read-only", http.StatusForbidden)
			return
		}

		staged, ok := s.stage(w, r, acc, user, key, limit)
		if !ok {
			return
		}
		defer staged.Close()

		if kind == kindCAS && staged.SHA256 != r.PathValue("hash") {
			acc.Refuse(user.Role, digestMismatch)
			http.Error(w, "sha256 of body does not match key", http.StatusBadRequest)
			return
		}

		var o cache.Outcome
		var err error
		if kind == kindAC {
			o, err = acc.Replace(r.Context(), user.Role, key, staged.File, staged.Size)
		} else {
			o, err = acc.Put(r.Context(), user.Role, key, staged.File, staged.Size)
		}
		s.respondWrite(w, user, key, o, err, http.StatusOK)
	})
}

// stage receives the body; on rejection it answers and returns false.
func (s *Server) stage(w http.ResponseWriter, r *http.Request, acc *cache.Access, user *auth.User, key string, limit int64) (*upload.Staged, bool) {
	staged, rj := s.stager.Stage(w, r, user.Username, limit)
	if rj == nil {
		return staged, true
	}
	acc.Refuse(user.Role, rj.Outcome)
	if rj.Err != nil {
		lvl := slog.LevelWarn
		if rj.Status >= 500 {
			lvl = slog.LevelError
		}
		s.log.Log(r.Context(), lvl, "upload failed", "key", key, "user", user.Username, "err", rj.Err)
	}
	rj.Respond(w)
	return nil, false
}

const digestMismatch cache.Outcome = "digest_mismatch"
