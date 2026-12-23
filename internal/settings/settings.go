// Package settings reads the server's environment once: parsing, defaults and
// validation all happen here, and every problem is reported together.
package settings

import (
	"errors"
	"fmt"
	"strconv"
	"time"

	"remote-cache/internal/server"
)

type Settings struct {
	ListenAddr string
	UsersFile  string
	// SpoolBase is where the upload spool directory is created; empty means os.TempDir.
	SpoolBase string
	Storage   Storage
	Limits    server.Limits
}

type Storage struct {
	Backend string // "disk" or "s3"

	DiskDir string
	// DiskMaxBytes caps the disk backend; 0 leaves it unbounded.
	DiskMaxBytes int64

	S3Bucket    string
	S3Prefix    string
	S3PathStyle bool

	// TierDir enables a size-capped local disk tier in front of the backend.
	TierDir      string
	TierMaxBytes int64
}

// FromEnv builds Settings from getenv, such as os.Getenv.
func FromEnv(getenv func(string) string) (Settings, error) {
	p := parser{getenv: getenv}
	or := func(key, fallback string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return fallback
	}

	s := Settings{
		ListenAddr: or("LISTEN_ADDR", ":3000"),
		UsersFile:  getenv("USERS_CONFIG_FILE"),
		SpoolBase:  getenv("SPOOL_DIR"),
		Storage: Storage{
			Backend:      or("STORAGE_BACKEND", "disk"),
			DiskDir:      or("CACHE_DIR", "./data"),
			DiskMaxBytes: p.bytes("CACHE_MAX_BYTES", 0),
			S3Bucket:     getenv("S3_BUCKET"),
			S3Prefix:     getenv("S3_PREFIX"),
			S3PathStyle:  getenv("S3_USE_PATH_STYLE") == "true",
			TierDir:      getenv("DISK_CACHE_DIR"),
			TierMaxBytes: p.bytes("DISK_CACHE_MAX_BYTES", 0),
		},
	}
	if s.UsersFile == "" {
		p.fail("USERS_CONFIG_FILE is required")
	}

	st := s.Storage
	switch st.Backend {
	case "disk":
		if st.DiskMaxBytes > 0 && st.TierDir != "" {
			p.fail("CACHE_MAX_BYTES and DISK_CACHE_DIR are mutually exclusive")
		}
	case "s3":
		if st.S3Bucket == "" {
			p.fail("S3_BUCKET is required when STORAGE_BACKEND=s3")
		}
	default:
		p.fail(fmt.Sprintf("unknown STORAGE_BACKEND %q (want disk|s3)", st.Backend))
	}
	if st.TierDir != "" && st.TierMaxBytes == 0 {
		p.fail("DISK_CACHE_MAX_BYTES must be set (> 0) when DISK_CACHE_DIR is set")
	}

	def := server.DefaultLimits()
	l := server.Limits{
		MaxNxBytes:           p.bytes("NX_MAX_ARTIFACT_BYTES", def.MaxNxBytes),
		MaxBlobBytes:         p.bytes("BAZEL_MAX_BLOB_BYTES", def.MaxBlobBytes),
		MaxActionResultBytes: p.bytes("BAZEL_MAX_ACTION_RESULT_BYTES", def.MaxActionResultBytes),
	}
	l.Upload.MaxSpoolBytes = p.bytes("BAZEL_MAX_SPOOL_BYTES", def.Upload.MaxSpoolBytes)
	l.Upload.MaxSpoolBytesPerUser = p.bytes("BAZEL_MAX_SPOOL_BYTES_PER_USER", l.Upload.MaxSpoolBytes/2)
	l.Upload.IdleTimeout = p.duration("BAZEL_UPLOAD_IDLE_TIMEOUT", def.Upload.IdleTimeout)
	l.Upload.MaxDuration = p.duration("BAZEL_UPLOAD_MAX_DURATION", def.Upload.MaxDuration)
	if l.Validate() != nil {
		largest, u := max(l.MaxNxBytes, l.MaxBlobBytes, l.MaxActionResultBytes), l.Upload
		p.fail(fmt.Sprintf("spool limits must satisfy max(NX_MAX_ARTIFACT_BYTES, BAZEL_MAX_BLOB_BYTES, BAZEL_MAX_ACTION_RESULT_BYTES) <= BAZEL_MAX_SPOOL_BYTES_PER_USER (default half of the total) <= BAZEL_MAX_SPOOL_BYTES, got %d <= %d <= %d",
			largest, u.MaxSpoolBytesPerUser, u.MaxSpoolBytes))
	}
	s.Limits = l

	return s, errors.Join(p.errs...)
}

type parser struct {
	getenv func(string) string
	errs   []error
}

func (p *parser) fail(msg string) { p.errs = append(p.errs, errors.New(msg)) }

// bytes reads a non-negative integer; unset, empty or 0 yields fallback.
func (p *parser) bytes(key string, fallback int64) int64 {
	v := p.getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		p.fail(fmt.Sprintf("%s must be a non-negative integer, got %q", key, v))
		return fallback
	}
	if n == 0 {
		return fallback
	}
	return n
}

// duration reads a non-negative duration; unset, empty or 0 yields fallback.
func (p *parser) duration(key string, fallback time.Duration) time.Duration {
	v := p.getenv(key)
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		p.fail(fmt.Sprintf("%s must be a duration such as 30s, got %q", key, v))
		return fallback
	}
	if d == 0 {
		return fallback
	}
	return d
}
