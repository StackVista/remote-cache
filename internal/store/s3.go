package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

type S3Store struct {
	client *s3.Client
	bucket string
	prefix string
}

// NewS3Client builds an S3 client using the default AWS credential chain, which
// covers IRSA (AWS_WEB_IDENTITY_TOKEN_FILE + AWS_ROLE_ARN), env vars, and
// AWS_PROFILE without per-mode branching.
func NewS3Client(ctx context.Context, pathStyle bool) (*s3.Client, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithHTTPClient(s3HTTPClient(s3ResponseHeaderTimeout)))
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}
	return s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.UsePathStyle = pathStyle
	}), nil
}

const s3ResponseHeaderTimeout = 30 * time.Second

// s3HTTPClient bounds connection setup and the wait for response headers but
// not the body, so large streaming transfers are not cut off.
func s3HTTPClient(headerTimeout time.Duration) *awshttp.BuildableClient {
	return awshttp.NewBuildableClient().WithTransportOptions(func(t *http.Transport) {
		t.ResponseHeaderTimeout = headerTimeout
		t.TLSHandshakeTimeout = 10 * time.Second
		t.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	})
}

// unavailable maps timeouts, throttling and 5xx answers to ErrUnavailable.
// Cancellation by the caller is left as is.
func unavailable(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, ErrUnavailable) {
		return err
	}
	var ne net.Error
	var re *smithyhttp.ResponseError
	switch {
	case errors.Is(err, context.DeadlineExceeded),
		errors.As(err, &ne) && ne.Timeout(),
		errors.As(err, &re) && re.Response != nil && re.Response.StatusCode >= 500:
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return err
}

// NewS3Store builds a Store backed by S3. prefix should end with "/" (or be empty)
// and identifies a subtree within the bucket — the caller composes the per-level prefix.
func NewS3Store(client *s3.Client, bucket, prefix string) *S3Store {
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return &S3Store{client: client, bucket: bucket, prefix: prefix}
}

func (s *S3Store) key(hash string) string {
	return s.prefix + hash
}

func (s *S3Store) Get(ctx context.Context, hash string) (io.ReadCloser, int64, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.key(hash)),
	})
	if err != nil {
		var nsk *s3types.NoSuchKey
		if errors.As(err, &nsk) {
			return nil, 0, ErrNotFound
		}
		if isHTTPStatus(err, http.StatusNotFound) {
			return nil, 0, ErrNotFound
		}
		return nil, 0, unavailable(err)
	}
	var size int64
	if out.ContentLength != nil {
		size = *out.ContentLength
	}
	return out.Body, size, nil
}

func (s *S3Store) Has(ctx context.Context, hash string) (bool, error) {
	_, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.key(hash)),
	})
	if err == nil {
		return true, nil
	}
	var nf *s3types.NotFound
	if errors.As(err, &nf) {
		return false, nil
	}
	if isHTTPStatus(err, http.StatusNotFound) {
		return false, nil
	}
	return false, unavailable(err)
}

func (s *S3Store) Put(ctx context.Context, hash string, r io.Reader, size int64) error {
	err := s.put(ctx, hash, r, size, aws.String("*"))
	if isHTTPStatus(err, http.StatusPreconditionFailed) {
		return ErrAlreadyExists
	}
	return unavailable(err)
}

// Replace overwrites unconditionally; S3 makes the swap atomic.
func (s *S3Store) Replace(ctx context.Context, hash string, r io.Reader, size int64) error {
	return unavailable(s.put(ctx, hash, r, size, nil))
}

// conditionalAttempts bounds retries of 409 ConditionalRequestConflict, which S3
// returns when a concurrent write races a conditional PUT; it does not mean the
// object exists.
const conditionalAttempts = 3

func (s *S3Store) put(ctx context.Context, hash string, r io.Reader, size int64, ifNoneMatch *string) error {
	seeker, _ := r.(io.ReadSeeker)
	var start int64
	if seeker != nil {
		var err error
		if start, err = seeker.Seek(0, io.SeekCurrent); err != nil {
			seeker = nil
		}
	}
	for attempt := 1; ; attempt++ {
		_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
			Bucket:        aws.String(s.bucket),
			Key:           aws.String(s.key(hash)),
			Body:          r,
			ContentLength: aws.Int64(size),
			IfNoneMatch:   ifNoneMatch,
		})
		if !isHTTPStatus(err, http.StatusConflict) {
			return err
		}
		if seeker == nil || attempt == conditionalAttempts {
			return fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		if _, serr := seeker.Seek(start, io.SeekStart); serr != nil {
			return fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
	}
}

// isHTTPStatus reports whether err carries a smithy HTTP response with the given status.
func isHTTPStatus(err error, status int) bool {
	var re *smithyhttp.ResponseError
	if errors.As(err, &re) && re.Response != nil {
		return re.Response.StatusCode == status
	}
	return false
}
