package server_test

import (
	"testing"

	"remote-cache/internal/server"
)

func TestLimitsValidate(t *testing.T) {
	if err := server.DefaultLimits().Validate(); err != nil {
		t.Fatalf("defaults: %v", err)
	}
	for name, mut := range map[string]func(*server.Limits){
		"zero value":        func(l *server.Limits) { *l = server.Limits{} },
		"zero idle timeout": func(l *server.Limits) { l.Upload.IdleTimeout = 0 },
		"blob above share":  func(l *server.Limits) { l.MaxBlobBytes = l.Upload.MaxSpoolBytesPerUser + 1 },
		"share above total": func(l *server.Limits) { l.Upload.MaxSpoolBytesPerUser = l.Upload.MaxSpoolBytes + 1 },
		"negative AC limit": func(l *server.Limits) { l.MaxActionResultBytes = -1 },
	} {
		l := server.DefaultLimits()
		mut(&l)
		if l.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestNewPanicsOnInvalidLimits(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("no panic")
		}
	}()
	server.New(nil, nil, nil, nil, server.Limits{}, t.TempDir())
}
