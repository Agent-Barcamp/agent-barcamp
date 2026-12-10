// Package blob keeps large transcript bodies in S3-compatible object
// storage.
package blob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// Store keeps objects by key.
type Store interface {
	// Put writes an object, replacing one under the same key.
	Put(ctx context.Context, key string, data []byte) error
	// Get reads an object.
	Get(ctx context.Context, key string) ([]byte, error)
	// Delete removes an object; deleting a missing object succeeds.
	Delete(ctx context.Context, key string) error
}

// Config configures an S3-compatible bucket.
type Config struct {
	// Endpoint is a URL (https://s3.example.org) or host:port, which uses
	// TLS unless Insecure is set.
	Endpoint string
	Bucket   string
	Region   string
	// AccessKey and SecretKey are static credentials. Without them the
	// standard AWS and MinIO environment variables and the instance's IAM
	// role are tried.
	AccessKey string
	SecretKey string
	Insecure  bool
}

// S3 is a bucket of S3-compatible object storage.
type S3 struct {
	client *minio.Client
	bucket string
}

// NewS3 returns the bucket of cfg. It does not contact the endpoint.
func NewS3(cfg Config) (*S3, error) {
	if cfg.Endpoint == "" || cfg.Bucket == "" {
		return nil, errors.New("object storage needs an endpoint and a bucket")
	}
	host, secure := cfg.Endpoint, !cfg.Insecure
	if strings.Contains(cfg.Endpoint, "://") {
		u, err := url.Parse(cfg.Endpoint)
		if err != nil {
			return nil, fmt.Errorf("object storage endpoint: %w", err)
		}
		if u.Path != "" && u.Path != "/" {
			return nil, errors.New("object storage endpoint must not have a path; set the bucket separately")
		}
		host, secure = u.Host, u.Scheme == "https"
	}
	var creds *credentials.Credentials
	if cfg.AccessKey != "" {
		creds = credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, "")
	} else {
		creds = credentials.NewChainCredentials([]credentials.Provider{
			&credentials.EnvAWS{}, &credentials.EnvMinio{}, &credentials.IAM{},
		})
	}
	client, err := minio.New(host, &minio.Options{Creds: creds, Secure: secure, Region: cfg.Region})
	if err != nil {
		return nil, err
	}
	return &S3{client: client, bucket: cfg.Bucket}, nil
}

// Check reports whether the bucket exists and the credentials reach it.
func (s *S3) Check(ctx context.Context) error {
	ok, err := s.client.BucketExists(ctx, s.bucket)
	if err != nil {
		return fmt.Errorf("object storage: %w", err)
	}
	if !ok {
		return fmt.Errorf("object storage: bucket %q does not exist", s.bucket)
	}
	return nil
}

// CreateBucket creates the bucket, for tests and development.
func (s *S3) CreateBucket(ctx context.Context) error {
	return s.client.MakeBucket(ctx, s.bucket, minio.MakeBucketOptions{})
}

// Put implements Store.
func (s *S3) Put(ctx context.Context, key string, data []byte) error {
	_, err := s.client.PutObject(ctx, s.bucket, key, bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{ContentType: "application/json"})
	return err
}

// Get implements Store.
func (s *S3) Get(ctx context.Context, key string) ([]byte, error) {
	obj, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = obj.Close() }()
	return io.ReadAll(obj)
}

// Delete implements Store.
func (s *S3) Delete(ctx context.Context, key string) error {
	return s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{})
}

// Keys lists the keys under a prefix, for tests and operations.
func (s *S3) Keys(ctx context.Context, prefix string) ([]string, error) {
	var out []string
	for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if obj.Err != nil {
			return nil, obj.Err
		}
		out = append(out, obj.Key)
	}
	return out, nil
}
