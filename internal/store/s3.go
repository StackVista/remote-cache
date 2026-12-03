package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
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
	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}
	return s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.UsePathStyle = pathStyle
	}), nil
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

func (s *S3Store) Get(hash string) (io.ReadCloser, int64, error) {
	out, err := s.client.GetObject(context.Background(), &s3.GetObjectInput{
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
		return nil, 0, err
	}
	var size int64
	if out.ContentLength != nil {
		size = *out.ContentLength
	}
	return out.Body, size, nil
}

func (s *S3Store) Has(hash string) (bool, error) {
	_, err := s.client.HeadObject(context.Background(), &s3.HeadObjectInput{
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
	return false, err
}

func (s *S3Store) Put(hash string, r io.Reader, size int64) error {
	err := s.put(hash, r, size, aws.String("*"))
	if isHTTPStatus(err, http.StatusPreconditionFailed) {
		return ErrAlreadyExists
	}
	return err
}

// Replace overwrites unconditionally; S3 makes the swap atomic.
func (s *S3Store) Replace(hash string, r io.Reader, size int64) error {
	return s.put(hash, r, size, nil)
}

// conditionalAttempts bounds retries of 409 ConditionalRequestConflict, which S3
// returns when a concurrent write races a conditional PUT; it does not mean the
// object exists.
const conditionalAttempts = 3

func (s *S3Store) put(hash string, r io.Reader, size int64, ifNoneMatch *string) error {
	seeker, _ := r.(io.ReadSeeker)
	var start int64
	if seeker != nil {
		var err error
		if start, err = seeker.Seek(0, io.SeekCurrent); err != nil {
			seeker = nil
		}
	}
	for attempt := 1; ; attempt++ {
		_, err := s.client.PutObject(context.Background(), &s3.PutObjectInput{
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
