// Package s3fake is a minimal in-memory S3 endpoint (path-style GET, HEAD and
// PUT with If-None-Match) for tests and local runs of the S3 backend.
package s3fake

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Put records one PUT request.
type Put struct {
	Key         string
	IfNoneMatch string
	Size        int
}

type Fake struct {
	mu        sync.Mutex
	objects   map[string][]byte
	puts      []Put
	conflicts int
}

// ConflictNext makes the next n conditional PUTs answer 409
// ConditionalRequestConflict, as S3 does when concurrent writes race.
func (f *Fake) ConflictNext(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.conflicts = n
}

func New() *Fake { return &Fake{objects: map[string][]byte{}} }

// Puts returns the PUT requests seen so far.
func (f *Fake) Puts() []Put {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Put(nil), f.puts...)
}

// Object returns the stored bytes for a "bucket/key" path.
func (f *Fake) Object(path string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.objects[path]
	return b, ok
}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method {
	case http.MethodPut:
		body, err := readBody(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		inm := r.Header.Get("If-None-Match")
		f.puts = append(f.puts, Put{Key: path, IfNoneMatch: inm, Size: len(body)})
		if inm == "*" && f.conflicts > 0 {
			f.conflicts--
			s3Error(w, http.StatusConflict, "ConditionalRequestConflict")
			return
		}
		if _, exists := f.objects[path]; exists && inm == "*" {
			s3Error(w, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
		f.objects[path] = body
		w.Header().Set("ETag", `"fake"`)
	case http.MethodGet, http.MethodHead:
		b, ok := f.objects[path]
		if !ok {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			s3Error(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.Header().Set("ETag", `"fake"`)
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(b)
		}
	default:
		http.Error(w, "unsupported", http.StatusMethodNotAllowed)
	}
}

func s3Error(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, code)
}

// readBody returns the payload, unwrapping aws-chunked framing when the SDK
// uses it for trailing checksums.
func readBody(r *http.Request) ([]byte, error) {
	if !strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") &&
		!strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		return io.ReadAll(r.Body)
	}
	br := bufio.NewReader(r.Body)
	var out bytes.Buffer
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		size, _, _ := strings.Cut(strings.TrimSpace(line), ";")
		n, err := strconv.ParseInt(size, 16, 64)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return out.Bytes(), nil
		}
		if _, err := io.CopyN(&out, br, n); err != nil {
			return nil, err
		}
		if _, err := br.Discard(2); err != nil {
			return nil, err
		}
	}
}

// Start serves the fake over TLS and returns a path-style client for it.
func Start(t testing.TB) (*Fake, *s3.Client) {
	t.Helper()
	f := New()
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	client := s3.New(s3.Options{
		Region:       "eu-central-1",
		Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
		HTTPClient:   srv.Client(),
	})
	return f, client
}
