package server_test

import (
	"bytes"
	"io"
	"net/http"
	"testing"
	"time"
)

func TestGetStalledReaderIsCutAndSteadyReaderCompletes(t *testing.T) {
	e := newTestEnv(t, idleTimeout(200*time.Millisecond))
	body := bytes.Repeat([]byte("x"), 64<<20)
	if st, _ := call(t, "PUT", e.srv.URL+"/v1/cache/big", basic(e, "ci-main"), body); st != 200 {
		t.Fatalf("put: %d", st)
	}
	get := func() *http.Response {
		req, _ := http.NewRequest("GET", e.srv.URL+"/v1/cache/big", nil)
		req.Header.Set("Authorization", basic(e, "ci-main"))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	stalled := get()
	defer stalled.Body.Close()
	time.Sleep(time.Second)
	n, err := io.Copy(io.Discard, stalled.Body)
	if err == nil || n >= int64(len(body)) {
		t.Fatalf("stalled reader got the full body (%d bytes, err %v)", n, err)
	}

	steady := get()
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
}
