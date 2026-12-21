// Package server wires the cache router, authenticator, and metrics into
// the Nx and Bazel remote-cache HTTP contracts.
package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"remote-cache/internal/auth"
	"remote-cache/internal/cache"
	"remote-cache/internal/metrics"
	"remote-cache/internal/upload"
)

var hashPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

type Server struct {
	auth    *auth.Authenticator
	metrics *metrics.Metrics
	log     *slog.Logger
	limits  Limits
	stager  *upload.Stager
	nx      *cache.Access
	ac, cas *cache.Access
}

// New builds the HTTP handler for the cache server. Uploads are staged in
// spoolDir (empty means os.TempDir). It panics on limits that fail Validate.
func New(c *cache.Cache, a *auth.Authenticator, m *metrics.Metrics, log *slog.Logger, l Limits, spoolDir string) http.Handler {
	if err := l.Validate(); err != nil {
		panic("server: " + err.Error())
	}
	s := &Server{
		auth: a, metrics: m, log: log, limits: l,
		stager: upload.NewStager(spoolDir, l.Upload),
		nx:     c.For(m.Nx()),
		ac:     c.For(m.Bazel(kindAC.route)),
		cas:    c.For(m.Bazel(kindCAS.route)),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.Handle("GET /metrics", m.Handler())
	mux.Handle("GET /v1/cache/{hash}", a.RequireAuth(http.HandlerFunc(s.handleGet)))
	mux.Handle("HEAD /v1/cache/{hash}", a.RequireAuth(http.HandlerFunc(s.handleHead)))
	mux.Handle("PUT /v1/cache/{hash}", a.RequireAuth(http.HandlerFunc(s.handlePut)))

	s.registerBazel(mux)

	return s.observe(mux)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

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
		method := metricMethod(r.Method)
		s.metrics.Requests.WithLabelValues(method, strconv.Itoa(rec.status), role).Inc()
		s.metrics.RequestDuration.WithLabelValues(method).Observe(dur.Seconds())

		s.log.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"user", user,
			"role", role,
			"content_length", r.ContentLength,
			"duration", dur,
		)
	})
}

// metricMethod keeps the method label to the routed methods so arbitrary
// client input cannot create series.
func metricMethod(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPut:
		return m
	}
	return "other"
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "OK")
}

// serveGet answers a GET from acc; key is only used for logging.
func (s *Server) serveGet(w http.ResponseWriter, r *http.Request, acc *cache.Access, key string) {
	user, _ := auth.UserFromContext(r.Context())
	res, o, err := acc.Get(r.Context(), user.Role, key)
	switch o {
	case cache.Miss:
		http.Error(w, "not found", http.StatusNotFound)
		return
	case cache.Busy:
		s.logFailure("cache get unavailable", key, user, err)
		http.Error(w, "backend busy, retry later", http.StatusServiceUnavailable)
		return
	case cache.Failed:
		s.logFailure("cache get failed", key, user, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	defer res.Body.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	if res.Size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(res.Size, 10))
	}
	w.WriteHeader(http.StatusOK)
	if err := copyWithIdleDeadline(w, res.Body, s.limits.Upload.IdleTimeout); err != nil {
		s.log.Warn("write response failed", "key", key, "err", err)
	}
}

// copyWithIdleDeadline cuts a client that accepts no data for idle, while a
// slow but progressing download continues. The write deadline only runs while
// writing or flushing to the client, never while waiting on src: an expired
// deadline cannot be extended on HTTP/2, and would cut a slow source.
func copyWithIdleDeadline(w http.ResponseWriter, src io.Reader, idle time.Duration) error {
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Now().Add(idle)); err != nil {
		_, err := io.Copy(w, src)
		return err
	}
	defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
	buf := make([]byte, 32<<10)
	for {
		_ = rc.SetWriteDeadline(time.Time{})
		n, rerr := src.Read(buf)
		if n > 0 {
			_ = rc.SetWriteDeadline(time.Now().Add(idle))
			if _, werr := w.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if rerr == io.EOF {
			_ = rc.SetWriteDeadline(time.Now().Add(idle))
			return rc.Flush()
		}
		if rerr != nil {
			return rerr
		}
	}
}

func (s *Server) serveHead(w http.ResponseWriter, r *http.Request, acc *cache.Access, key string) {
	user, _ := auth.UserFromContext(r.Context())
	switch o, err := acc.Has(r.Context(), user.Role, key); o {
	case cache.Hit:
		w.WriteHeader(http.StatusOK)
	case cache.Miss:
		http.Error(w, "not found", http.StatusNotFound)
	case cache.Busy:
		s.logFailure("cache has unavailable", key, user, err)
		http.Error(w, "backend busy, retry later", http.StatusServiceUnavailable)
	default:
		s.logFailure("cache has failed", key, user, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

// logFailure logs a store error; a client that went away is not a server error.
func (s *Server) logFailure(msg, key string, user *auth.User, err error) {
	lvl := slog.LevelError
	if errors.Is(err, context.Canceled) {
		lvl = slog.LevelDebug
	}
	s.log.Log(context.Background(), lvl, msg, "key", key, "user", user.Username, "err", err)
}

// fullStatus answers a write that does not fit under the size cap. sbt treats
// 403 as a refused write and stops writing, but keeps reading; any 5xx makes it
// stop reading too for a minute.
const fullStatus = http.StatusForbidden

// respondWrite answers a write outcome; existsStatus is the protocol's answer
// to an entry that is already there.
func (s *Server) respondWrite(w http.ResponseWriter, user *auth.User, key string, o cache.Outcome, err error, existsStatus int) {
	if err != nil {
		s.logFailure("cache write failed", key, user, err)
	}
	switch o {
	case cache.Stored:
		w.WriteHeader(http.StatusOK)
	case cache.Exists:
		if existsStatus == http.StatusOK {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, "already exists", existsStatus)
	case cache.Forbidden:
		http.Error(w, "role is read-only", http.StatusForbidden)
	case cache.Full:
		http.Error(w, "cache is full", fullStatus)
	case cache.Busy:
		http.Error(w, "backend busy, retry later", http.StatusServiceUnavailable)
	default:
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func nxKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	hash := r.PathValue("hash")
	if !hashPattern.MatchString(hash) {
		http.Error(w, "invalid hash", http.StatusBadRequest)
		return "", false
	}
	return cache.NxKey(hash), true
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	if key, ok := nxKey(w, r); ok {
		s.serveGet(w, r, s.nx, key)
	}
}

func (s *Server) handleHead(w http.ResponseWriter, r *http.Request) {
	if key, ok := nxKey(w, r); ok {
		s.serveHead(w, r, s.nx, key)
	}
}

func (s *Server) handlePut(w http.ResponseWriter, r *http.Request) {
	key, ok := nxKey(w, r)
	if !ok {
		return
	}
	if r.ContentLength <= 0 {
		http.Error(w, "Content-Length required", http.StatusLengthRequired)
		return
	}
	user, _ := auth.UserFromContext(r.Context())
	if !user.Role.CanWrite() {
		s.stager.Drain(w, r, s.limits.MaxNxBytes)
		s.nx.Refuse(user.Role, cache.Forbidden)
		http.Error(w, "role is read-only", http.StatusForbidden)
		return
	}
	staged, ok := s.stage(w, r, s.nx, user, key, s.limits.MaxNxBytes)
	if !ok {
		return
	}
	defer staged.Close()
	o, err := s.nx.Put(r.Context(), user.Role, key, staged.File, staged.Size)
	s.respondWrite(w, user, key, o, err, http.StatusConflict)
}
