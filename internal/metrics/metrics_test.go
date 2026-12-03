package metrics_test

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"remote-cache/internal/auth"
	"remote-cache/internal/cache"
	"remote-cache/internal/metrics"
	"remote-cache/internal/upload"
)

func TestNxWriteResultsKeepTheirLabels(t *testing.T) {
	m := metrics.New()
	nx := m.Nx()
	for _, o := range []cache.Outcome{cache.Stored, cache.Exists, cache.Forbidden, cache.Full, cache.Busy, cache.Failed, upload.TooLarge, "digest_mismatch"} {
		nx.Write(auth.RoleCIMain, auth.LevelMain, o)
	}
	w := httptest.NewRecorder()
	m.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	body, _ := io.ReadAll(w.Body)
	var results []string
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(line, "cache_writes_total{") {
			results = append(results, line)
		}
	}
	want := []string{
		`cache_writes_total{level="main",result="conflict",role="ci-main"} 1`,
		`cache_writes_total{level="main",result="error",role="ci-main"} 5`,
		`cache_writes_total{level="main",result="forbidden",role="ci-main"} 1`,
		`cache_writes_total{level="main",result="ok",role="ci-main"} 1`,
	}
	if strings.Join(results, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got\n%s\nwant\n%s", strings.Join(results, "\n"), strings.Join(want, "\n"))
	}
}
