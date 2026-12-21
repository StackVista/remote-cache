package upload_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"remote-cache/internal/cache"
	"remote-cache/internal/upload"
)

var limits = upload.Limits{MaxSpoolBytes: 100, MaxSpoolBytesPerUser: 60, IdleTimeout: time.Second, MaxDuration: time.Minute}

func put(body io.Reader, length int64) *http.Request {
	r := httptest.NewRequest("PUT", "/cas/x", body)
	r.ContentLength = length
	return r
}

func TestStageHashesAndCleansUp(t *testing.T) {
	dir := t.TempDir()
	s := upload.NewStager(dir, limits)
	st, rj := s.Stage(httptest.NewRecorder(), put(strings.NewReader("hello"), -1), "u", 50)
	if rj != nil {
		t.Fatalf("rejected: %+v", rj)
	}
	sum := sha256.Sum256([]byte("hello"))
	if st.Size != 5 || st.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("staged %d bytes, sum %s", st.Size, st.SHA256)
	}
	if got, _ := io.ReadAll(st.File); string(got) != "hello" {
		t.Fatalf("not rewound: %q", got)
	}
	st.Close()
	if files, _ := os.ReadDir(dir); len(files) != 0 {
		t.Fatalf("leftovers: %v", files)
	}
}

func TestStageRejections(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name   string
		dir    string
		req    *http.Request
		limit  int64
		status int
		out    cache.Outcome
	}{
		{"declared oversize", dir, put(strings.NewReader(strings.Repeat("x", 51)), 51), 50, 413, upload.TooLarge},
		{"chunked oversize", dir, put(strings.NewReader(strings.Repeat("x", 51)), -1), 50, 413, upload.TooLarge},
		{"over the user's share", dir, put(strings.NewReader("x"), 61), 70, 503, upload.Overloaded},
		{"chunked reserves the limit", dir, put(strings.NewReader("x"), -1), 70, 503, upload.Overloaded},
		{"broken body", dir, put(failing{}, -1), 50, 400, upload.BadBody},
		{"unusable spool", filepath.Join(dir, "missing"), put(strings.NewReader("x"), 1), 50, 500, cache.Failed},
	} {
		st, rj := upload.NewStager(tc.dir, limits).Stage(httptest.NewRecorder(), tc.req, "u", tc.limit)
		if st != nil {
			st.Close()
		}
		if rj == nil || rj.Status != tc.status || rj.Outcome != tc.out {
			t.Errorf("%s: got %+v", tc.name, rj)
		}
	}
	if files, _ := os.ReadDir(dir); len(files) != 0 {
		t.Fatalf("leftovers: %v", files)
	}
}

type failing struct{}

func (failing) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// blocking holds its reservation until released; started closes once the
// upload has reserved its share and begun reading.
type blocking struct {
	once             *sync.Once
	started, release chan struct{}
}

func (b blocking) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.started) })
	<-b.release
	return 0, io.EOF
}

func TestBudgetIsPerUserAndReleased(t *testing.T) {
	s := upload.NewStager(t.TempDir(), limits)
	hold := blocking{new(sync.Once), make(chan struct{}), make(chan struct{})}
	done := make(chan *upload.Rejection, 1)
	go func() {
		st, rj := s.Stage(httptest.NewRecorder(), put(hold, 60), "a", 60)
		if st != nil {
			st.Close()
		}
		done <- rj
	}()
	select {
	case <-hold.started:
	case rj := <-done:
		t.Fatalf("held upload rejected: %+v", rj)
	case <-time.After(2 * time.Second):
		t.Fatal("held upload never started")
	}
	stage := func(user string, n int64) *upload.Rejection {
		st, rj := s.Stage(httptest.NewRecorder(), put(strings.NewReader(strings.Repeat("x", int(n))), n), user, 60)
		if st != nil {
			st.Close()
		}
		return rj
	}
	if rj := stage("a", 1); rj == nil || rj.Outcome != upload.Overloaded {
		t.Fatalf("user share not enforced: %+v", rj)
	}
	if rj := stage("b", 40); rj != nil {
		t.Fatalf("another user is starved: %+v", rj)
	}
	if rj := stage("b", 41); rj == nil || rj.Outcome != upload.Overloaded {
		t.Fatalf("total budget not enforced: %+v", rj)
	}
	close(hold.release)
	if rj := <-done; rj != nil {
		t.Fatalf("held upload: %+v", rj)
	}
	if rj := stage("a", 60); rj != nil {
		t.Fatalf("budget not released: %+v", rj)
	}
}

func TestRejectionRespond(t *testing.T) {
	w := httptest.NewRecorder()
	(&upload.Rejection{Status: 503, Message: "busy", Outcome: upload.Overloaded, Close: true}).Respond(w)
	if w.Code != 503 || w.Header().Get("Retry-After") == "" || w.Header().Get("Connection") != "close" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
}

func TestPrepareDirRemovesLeftovers(t *testing.T) {
	base := t.TempDir()
	dir, err := upload.PrepareDir(base)
	if err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, "bazel-put-stale")
	if err := os.WriteFile(stale, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir2, err := upload.PrepareDir(base)
	if err != nil || dir2 != dir {
		t.Fatalf("dir %q err %v", dir2, err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("leftover spool file survived startup: %v", err)
	}
}

func TestSpoolBudgetHeldUntilStagedClosed(t *testing.T) {
	s := upload.NewStager(t.TempDir(), limits)
	body := strings.Repeat("x", 40)
	var held []*upload.Staged
	var rejected int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, rj := s.Stage(httptest.NewRecorder(), put(strings.NewReader(body), 40), "u"+string(rune('a'+i)), 40)
			mu.Lock()
			defer mu.Unlock()
			if rj != nil {
				rejected++
				return
			}
			held = append(held, st)
		}()
	}
	wg.Wait()
	if len(held) != 2 || rejected != 6 {
		t.Fatalf("staged %d, rejected %d; want 2 and 6 for a budget of 100", len(held), rejected)
	}
	held[0].Close()
	held[0].Close()
	st, rj := s.Stage(httptest.NewRecorder(), put(strings.NewReader(body), 40), "z", 40)
	if rj != nil {
		t.Fatalf("budget not returned by Close: %+v", rj)
	}
	if _, rj := s.Stage(httptest.NewRecorder(), put(strings.NewReader(body), 40), "y", 40); rj == nil {
		t.Fatal("double Close released the reservation twice")
	}
	st.Close()
	held[1].Close()
}
