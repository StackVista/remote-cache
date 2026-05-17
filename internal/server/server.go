// Package server wires the cache router, authenticator, and metrics into
// the Nx remote-cache HTTP contract.
package server

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"cache-nx/internal/auth"
	"cache-nx/internal/cache"
	"cache-nx/internal/metrics"
	"cache-nx/internal/store"
)

var hashPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

type Server struct {
	cache   *cache.Cache
	auth    *auth.Authenticator
	metrics *metrics.Metrics
	log     *slog.Logger
}

// New builds the HTTP handler for the cache server.
func New(c *cache.Cache, a *auth.Authenticator, m *metrics.Metrics, log *slog.Logger) http.Handler {
	s := &Server{cache: c, auth: a, metrics: m, log: log}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.Handle("GET /metrics", m.Handler())
	mux.Handle("GET /v1/cache/{hash}", a.RequireAuth(http.HandlerFunc(s.handleGet)))
	mux.Handle("HEAD /v1/cache/{hash}", a.RequireAuth(http.HandlerFunc(s.handleHead)))
	mux.Handle("PUT /v1/cache/{hash}", a.RequireAuth(http.HandlerFunc(s.handlePut)))

	return s.observe(mux)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (s *Server) observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(auth.WithReqState(r.Context()))
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		dur := time.Since(start)

		role, user := "", ""
		if u, ok := auth.UserFromContext(r.Context()); ok {
			role = string(u.Role)
			user = u.Username
		}
		s.metrics.Requests.WithLabelValues(r.Method, strconv.Itoa(rec.status), role).Inc()
		s.metrics.RequestDuration.WithLabelValues(r.Method).Observe(dur.Seconds())

		s.log.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"user", user,
			"role", role,
			"duration", dur,
		)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "OK")
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	if !hashPattern.MatchString(hash) {
		http.Error(w, "invalid hash", http.StatusBadRequest)
		return
	}
	user, _ := auth.UserFromContext(r.Context())
	res, err := s.cache.Get(user.Role, hash)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.metrics.Misses.WithLabelValues(string(user.Role)).Inc()
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		s.log.Error("cache get failed", "hash", hash, "user", user.Username, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	defer res.Body.Close()
	s.metrics.Hits.WithLabelValues(string(res.Level), string(user.Role)).Inc()
	w.Header().Set("Content-Type", "application/octet-stream")
	if res.Size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(res.Size, 10))
	}
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, res.Body); err != nil {
		s.log.Warn("write response failed", "hash", hash, "err", err)
	}
}

func (s *Server) handleHead(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	if !hashPattern.MatchString(hash) {
		http.Error(w, "invalid hash", http.StatusBadRequest)
		return
	}
	user, _ := auth.UserFromContext(r.Context())
	res, err := s.cache.Has(user.Role, hash)
	if err != nil {
		s.log.Error("cache has failed", "hash", hash, "user", user.Username, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !res.Found {
		s.metrics.Misses.WithLabelValues(string(user.Role)).Inc()
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	s.metrics.Hits.WithLabelValues(string(res.Level), string(user.Role)).Inc()
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handlePut(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	if !hashPattern.MatchString(hash) {
		http.Error(w, "invalid hash", http.StatusBadRequest)
		return
	}
	if r.ContentLength <= 0 {
		http.Error(w, "Content-Length required", http.StatusLengthRequired)
		return
	}
	user, _ := auth.UserFromContext(r.Context())
	lvl, err := s.cache.Put(user.Role, hash, r.Body, r.ContentLength)
	if err != nil {
		if errors.Is(err, cache.ErrForbidden) {
			s.metrics.Writes.WithLabelValues("", string(user.Role), "forbidden").Inc()
			http.Error(w, "role is read-only", http.StatusForbidden)
			return
		}
		if errors.Is(err, store.ErrAlreadyExists) {
			s.metrics.Writes.WithLabelValues(string(lvl), string(user.Role), "conflict").Inc()
			http.Error(w, "already exists", http.StatusConflict)
			return
		}
		s.metrics.Writes.WithLabelValues(string(lvl), string(user.Role), "error").Inc()
		s.log.Error("cache put failed", "hash", hash, "user", user.Username, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.metrics.Writes.WithLabelValues(string(lvl), string(user.Role), "ok").Inc()
	w.WriteHeader(http.StatusOK)
}
