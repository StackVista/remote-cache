package settings_test

import (
	"strings"
	"testing"
	"time"

	"remote-cache/internal/server"
	"remote-cache/internal/settings"
)

func env(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func TestDefaults(t *testing.T) {
	s, err := settings.FromEnv(env(map[string]string{"USERS_CONFIG_FILE": "/u.yaml"}))
	if err != nil {
		t.Fatal(err)
	}
	if s.ListenAddr != ":3000" || s.Storage.Backend != "disk" || s.Storage.DiskDir != "./data" {
		t.Fatalf("%+v", s)
	}
	if s.Limits != server.DefaultLimits() {
		t.Fatalf("limits %+v, want %+v", s.Limits, server.DefaultLimits())
	}
}

func TestZeroMeansDefaultAndPerUserFollowsTotal(t *testing.T) {
	s, err := settings.FromEnv(env(map[string]string{
		"USERS_CONFIG_FILE":         "/u.yaml",
		"BAZEL_MAX_BLOB_BYTES":      "0",
		"BAZEL_MAX_SPOOL_BYTES":     "4294967296",
		"BAZEL_UPLOAD_IDLE_TIMEOUT": "5s",
		"S3_USE_PATH_STYLE":         "true",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if s.Limits.MaxBlobBytes != server.DefaultLimits().MaxBlobBytes {
		t.Errorf("blob %d", s.Limits.MaxBlobBytes)
	}
	if u := s.Limits.Upload; u.MaxSpoolBytesPerUser != 2<<30 || u.IdleTimeout != 5*time.Second {
		t.Errorf("upload %+v", u)
	}
	if !s.Storage.S3PathStyle {
		t.Error("path style not read")
	}
}

func TestSpoolInvariant(t *testing.T) {
	for name, kv := range map[string]map[string]string{
		"per user below the largest body": {"BAZEL_MAX_SPOOL_BYTES_PER_USER": "1000", "BAZEL_MAX_BLOB_BYTES": "1001"},
		"per user below the nx limit":     {"BAZEL_MAX_SPOOL_BYTES_PER_USER": "1000", "BAZEL_MAX_BLOB_BYTES": "10", "BAZEL_MAX_ACTION_RESULT_BYTES": "10", "NX_MAX_ARTIFACT_BYTES": "1001"},
		"per user below the action limit": {"BAZEL_MAX_SPOOL_BYTES_PER_USER": "1000", "BAZEL_MAX_BLOB_BYTES": "10", "BAZEL_MAX_ACTION_RESULT_BYTES": "1001"},
		"per user above the total":        {"BAZEL_MAX_SPOOL_BYTES_PER_USER": "2000", "BAZEL_MAX_SPOOL_BYTES": "1500", "BAZEL_MAX_BLOB_BYTES": "10", "BAZEL_MAX_ACTION_RESULT_BYTES": "10"},
		"default share below the blob":    {"BAZEL_MAX_SPOOL_BYTES": "1000", "BAZEL_MAX_BLOB_BYTES": "600"},
	} {
		kv["USERS_CONFIG_FILE"] = "/u.yaml"
		if _, err := settings.FromEnv(env(kv)); err == nil || !strings.Contains(err.Error(), "spool limits") {
			t.Errorf("%s: %v", name, err)
		}
	}
	ok := map[string]string{"USERS_CONFIG_FILE": "/u.yaml", "BAZEL_MAX_SPOOL_BYTES": "1000", "BAZEL_MAX_BLOB_BYTES": "500", "BAZEL_MAX_ACTION_RESULT_BYTES": "500", "NX_MAX_ARTIFACT_BYTES": "500"}
	if _, err := settings.FromEnv(env(ok)); err != nil {
		t.Errorf("limits at the bounds: %v", err)
	}
}

func TestReportsEveryProblem(t *testing.T) {
	_, err := settings.FromEnv(env(map[string]string{
		"STORAGE_BACKEND":           "s3",
		"BAZEL_MAX_BLOB_BYTES":      "-1",
		"BAZEL_UPLOAD_MAX_DURATION": "soon",
		"DISK_CACHE_DIR":            "/tier",
	}))
	if err == nil {
		t.Fatal("accepted")
	}
	for _, want := range []string{"USERS_CONFIG_FILE", "S3_BUCKET", "BAZEL_MAX_BLOB_BYTES", "BAZEL_UPLOAD_MAX_DURATION", "DISK_CACHE_MAX_BYTES"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %s in %v", want, err)
		}
	}
}

func TestStorageRules(t *testing.T) {
	for name, tc := range map[string]struct {
		kv   map[string]string
		want string
	}{
		"unknown backend":         {map[string]string{"STORAGE_BACKEND": "tape"}, "unknown STORAGE_BACKEND"},
		"capped disk with a tier": {map[string]string{"CACHE_MAX_BYTES": "1000", "DISK_CACHE_DIR": "/t", "DISK_CACHE_MAX_BYTES": "10"}, "mutually exclusive"},
		"uncapped disk with tier": {map[string]string{"DISK_CACHE_DIR": "/t", "DISK_CACHE_MAX_BYTES": "10"}, ""},
		"s3 with tier":            {map[string]string{"STORAGE_BACKEND": "s3", "S3_BUCKET": "b", "DISK_CACHE_DIR": "/t", "DISK_CACHE_MAX_BYTES": "10"}, ""},
	} {
		tc.kv["USERS_CONFIG_FILE"] = "/u.yaml"
		_, err := settings.FromEnv(env(tc.kv))
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
