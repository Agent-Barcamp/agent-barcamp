// Package testblob gives tests a fresh bucket on the S3-compatible storage
// named by BARCAMP_TEST_S3_URL, and skips them when the variable is unset.
//
// Start MinIO locally with
//
//	docker run -d -p 127.0.0.1:9000:9000 pgsty/minio:RELEASE.2026-08-04T00-00-00Z server /data
//
// and set BARCAMP_TEST_S3_URL=http://minioadmin:minioadmin@127.0.0.1:9000.
package testblob

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/blob"
)

// EnvVar names the test storage: a URL with the credentials as user info.
const EnvVar = "BARCAMP_TEST_S3_URL"

// Config returns the configuration of a new, empty bucket.
func Config(t testing.TB) blob.Config {
	t.Helper()
	raw := os.Getenv(EnvVar)
	if raw == "" {
		t.Skip(EnvVar + " is not set")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	secret, _ := u.User.Password()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	cfg := blob.Config{
		Endpoint:  u.Scheme + "://" + u.Host,
		Bucket:    "test-" + hex.EncodeToString(b),
		AccessKey: u.User.Username(),
		SecretKey: secret,
	}
	s, err := blob.NewS3(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateBucket(context.Background()); err != nil {
		t.Fatalf("create test bucket: %v", err)
	}
	return cfg
}

// New returns a new, empty bucket.
func New(t testing.TB) *blob.S3 {
	t.Helper()
	s, err := blob.NewS3(Config(t))
	if err != nil {
		t.Fatal(err)
	}
	return s
}
