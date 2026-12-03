package cache_test

import (
	"testing"

	"remote-cache/internal/cache"
)

func TestKeyLayout(t *testing.T) {
	for got, want := range map[string]string{
		cache.NxKey("abc"):                     "nx/abc",
		cache.BazelKey(cache.BazelAction, "h"): "bazel/action/h",
		cache.BazelKey(cache.BazelBlob, "h"):   "bazel/blob/h",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
