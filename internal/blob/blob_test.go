package blob_test

import (
	"context"
	"slices"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/blob"
	"github.com/Agent-Barcamp/agent-barcamp/internal/testblob"
)

func TestS3(t *testing.T) {
	s := testblob.New(t)
	ctx := context.Background()
	if err := s.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, "2026-12/a/1.json", []byte(`[1]`)); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, "2026-12/a/1.json")
	if err != nil || string(got) != "[1]" {
		t.Fatalf("get %q %v", got, err)
	}
	keys, err := s.Keys(ctx, "2026-12/")
	if err != nil || !slices.Equal(keys, []string{"2026-12/a/1.json"}) {
		t.Fatalf("keys %v %v", keys, err)
	}
	if err := s.Delete(ctx, "2026-12/a/1.json"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "2026-12/a/1.json"); err != nil {
		t.Fatalf("deleting a missing object: %v", err)
	}
	if _, err := s.Get(ctx, "2026-12/a/1.json"); err == nil {
		t.Fatal("deleted object still readable")
	}

	cfg := testblob.Config(t)
	cfg.Bucket = "does-not-exist-here"
	missing, err := blob.NewS3(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := missing.Check(ctx); err == nil {
		t.Fatal("missing bucket passes the check")
	}
	if _, err := blob.NewS3(blob.Config{Endpoint: "https://s3.example.org/bucket", Bucket: "b"}); err == nil {
		t.Fatal("endpoint with a path accepted")
	}
}
