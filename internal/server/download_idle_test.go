package server_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"remote-cache/internal/store"
)

func forEachProto(t *testing.T, f func(t *testing.T, major int, opts ...setupOpt)) {
	t.Run("http1", func(t *testing.T) { f(t, 1) })
	t.Run("http2", func(t *testing.T) { f(t, 2, http2()) })
}

func getBlob(t *testing.T, e *testEnv, wantMajor int) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("GET", e.srv.URL+"/v1/cache/big", nil)
	req.Header.Set("Authorization", basic(e, "ci-main"))
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.ProtoMajor != wantMajor {
		t.Fatalf("proto %d, want %d", resp.ProtoMajor, wantMajor)
	}
	return resp
}

func TestGetStalledReaderIsCutAndSteadyReaderCompletes(t *testing.T) {
	forEachProto(t, func(t *testing.T, major int, opts ...setupOpt) {
		e := newTestEnv(t, append(opts, idleTimeout(200*time.Millisecond))...)
		body := bytes.Repeat([]byte("x"), 64<<20)
		req, _ := http.NewRequest("PUT", e.srv.URL+"/v1/cache/big", bytes.NewReader(body))
		req.Header.Set("Authorization", basic(e, "ci-main"))
		put, err := e.client.Do(req)
		if err != nil || put.StatusCode != 200 {
			t.Fatalf("put: %v %v", put, err)
		}
		put.Body.Close()

		stalled := getBlob(t, e, major)
		defer stalled.Body.Close()
		time.Sleep(time.Second)
		n, err := io.Copy(io.Discard, stalled.Body)
		if err == nil || n >= int64(len(body)) {
			t.Fatalf("stalled reader got the full body (%d bytes, err %v)", n, err)
		}

		steady := getBlob(t, e, major)
		defer steady.Body.Close()
		buf := make([]byte, 4<<20)
		var got int
		for {
			k, err := steady.Body.Read(buf)
			got += k
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("steady reader: %v after %d bytes", err, got)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if got != len(body) {
			t.Fatalf("steady reader got %d bytes, want %d", got, len(body))
		}
	})
}

type slowStore struct {
	store.Store
	pause time.Duration
}

func (s slowStore) Get(context.Context, string) (io.ReadCloser, int64, error) {
	return &slowReader{left: 3, pause: s.pause}, -1, nil
}

type slowReader struct {
	left  int
	pause time.Duration
}

func (r *slowReader) Read(p []byte) (int, error) {
	time.Sleep(r.pause)
	if r.left == 0 {
		return 0, io.EOF
	}
	r.left--
	return copy(p, bytes.Repeat([]byte("y"), 1000)), nil
}

func (r *slowReader) Close() error { return nil }

func TestGetSlowSourceDoesNotCutHealthyDownload(t *testing.T) {
	forEachProto(t, func(t *testing.T, major int, opts ...setupOpt) {
		idle := 100 * time.Millisecond
		e := newTestEnvWith(t, func(string) (store.Store, store.Store) {
			return slowStore{pause: 3 * idle}, slowStore{pause: 3 * idle}
		}, append(opts, idleTimeout(idle))...)
		resp := getBlob(t, e, major)
		defer resp.Body.Close()
		got, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != 200 || len(got) != 3000 {
			t.Fatalf("status %d, %d bytes, err %v; want 200 and 3000 bytes", resp.StatusCode, len(got), err)
		}
	})
}
