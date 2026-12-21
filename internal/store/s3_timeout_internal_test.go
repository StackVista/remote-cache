package store

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func stalledS3(t *testing.T, headerTimeout time.Duration) *S3Store {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(func() { close(release); srv.Close() })
	client := s3.New(s3.Options{
		Region:           "eu-central-1",
		Credentials:      credentials.NewStaticCredentialsProvider("test", "test", ""),
		BaseEndpoint:     aws.String(srv.URL),
		UsePathStyle:     true,
		HTTPClient:       s3HTTPClient(headerTimeout),
		RetryMaxAttempts: 1,
	})
	return NewS3Store(client, "bucket", "main/")
}

func TestS3StalledResponseIsUnavailable(t *testing.T) {
	s := stalledS3(t, 100*time.Millisecond)
	start := time.Now()
	_, _, err := s.Get(context.Background(), "k")
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("get: %v, want ErrUnavailable", err)
	}
	if _, err := s.Has(context.Background(), "k"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("has: %v, want ErrUnavailable", err)
	}
	if err := s.Put(context.Background(), "k", strings.NewReader("v"), 1); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("put: %v, want ErrUnavailable", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestS3CancelledContextReturnsPromptly(t *testing.T) {
	s := stalledS3(t, time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	cancelled := make(chan struct{})
	go func() { <-ctx.Done(); close(cancelled) }()
	start := time.Now()
	_, _, err := s.Get(ctx, "k")
	<-cancelled
	if err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("get returned %v after %v", err, time.Since(start))
	}
	ctx, cancel = context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	if _, _, err := s.Get(ctx, "k"); !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnavailable) {
		t.Fatalf("cancelled get: %v, want plain context.Canceled", err)
	}
}

func TestUnavailableMapsServerErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `<Error><Code>SlowDown</Code></Error>`, http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	client := s3.New(s3.Options{
		Region:           "eu-central-1",
		Credentials:      credentials.NewStaticCredentialsProvider("test", "test", ""),
		BaseEndpoint:     aws.String(srv.URL),
		UsePathStyle:     true,
		RetryMaxAttempts: 1,
	})
	s := NewS3Store(client, "bucket", "main/")
	if _, _, err := s.Get(context.Background(), "k"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("503: %v, want ErrUnavailable", err)
	}
}
