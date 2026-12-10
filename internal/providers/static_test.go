package providers

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestMatchRepoGlob(t *testing.T) {
	cases := []struct {
		glob, repo string
		want       bool
	}{
		{"acme/api", "acme/api", true},
		{"acme/api", "acme/apis", false},
		{"acme/*", "acme/api", true},
		{"acme/*", "acme/sub/api", false},
		{"acme/**", "acme/sub/api", true},
		{"acme/**", "acme", true},
		{"**", "x/y/z", true},
		{"acme/a*i", "acme/api", true},
		{"acme/a*i", "acme/apx", false},
		{"*/api", "acme/api", true},
		{"acme/**/api", "acme/a/b/api", true},
		{"acme/**/api", "acme/a/b/web", false},
	}
	for _, c := range cases {
		if got := MatchRepoGlob(c.glob, c.repo); got != c.want {
			t.Errorf("MatchRepoGlob(%q, %q) = %v, want %v", c.glob, c.repo, got, c.want)
		}
	}
}

func TestStatic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.json")
	cfg := `{"rules": [
		{"groups": ["developers"], "repos": ["acme/*"]},
		{"people": ["carol"], "repos": ["secret/vault", "other/**"]}
	]}`
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := LoadStatic(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	alice := Subject{Person: "alice", Groups: []string{"developers"}}
	carol := Subject{Person: "carol"}

	check := func(s Subject, repo string, want bool) {
		t.Helper()
		got, err := p.CanRead(ctx, s, repo)
		if err != nil || got != want {
			t.Errorf("CanRead(%s, %s) = %v, %v; want %v", s.Person, repo, got, err, want)
		}
	}
	check(alice, "acme/api", true)
	check(alice, "secret/vault", false)
	check(carol, "secret/vault", true)
	check(carol, "acme/api", false)
	check(carol, "other/x/y", true)

	if ok, _ := p.RepoExists(ctx, "acme/web"); !ok {
		t.Error("acme/web should exist")
	}
	if ok, _ := p.RepoExists(ctx, "nobody/knows"); ok {
		t.Error("nobody/knows should not exist")
	}
	repos, _ := p.ReadableRepos(ctx, carol)
	if !slices.Equal(repos, []string{"secret/vault"}) {
		t.Errorf("ReadableRepos(carol) = %v", repos)
	}
}

func TestStaticRejectsUnknownFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.json")
	if err := os.WriteFile(path, []byte(`{"rules": [], "extra": 1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadStatic(path); err == nil {
		t.Fatal("want error for unknown field")
	}
}

func TestSubjectInGroup(t *testing.T) {
	s := Subject{Person: "a", Groups: []string{"ops"}}
	if !s.InGroup("ops") || s.InGroup("") || s.InGroup("admins") {
		t.Error("InGroup wrong")
	}
}
