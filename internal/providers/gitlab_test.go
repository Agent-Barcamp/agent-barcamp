package providers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeGitLab serves the few API v4 endpoints the provider uses.
type fakeGitLab struct {
	calls   atomic.Int64
	mu      sync.Mutex
	members map[string]int // "<project id>/<user id>" -> access level
}

func (f *fakeGitLab) setMember(key string, level int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.members[key] = level
}

func (f *fakeGitLab) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.calls.Add(1)
	if r.Header.Get("Private-Token") != "secret" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch {
	case r.URL.Path == "/api/v4/users":
		switch r.URL.Query().Get("username") {
		case "alice":
			write([]map[string]any{{"id": 1, "username": "alice", "state": "active"}})
		case "bob":
			write([]map[string]any{{"id": 2, "username": "bob", "state": "active"}})
		case "blocked":
			write([]map[string]any{{"id": 3, "username": "blocked", "state": "blocked"}})
		default:
			write([]map[string]any{})
		}
	case r.URL.EscapedPath() == "/api/v4/projects/acme%2Fapi":
		write(map[string]any{"id": 10, "path_with_namespace": "acme/api", "visibility": "private"})
	case r.URL.EscapedPath() == "/api/v4/projects/acme%2Fdocs":
		write(map[string]any{"id": 11, "path_with_namespace": "acme/docs", "visibility": "internal"})
	case r.URL.Path == "/api/v4/projects/10/members/all/1", r.URL.Path == "/api/v4/projects/10/members/all/2":
		key := r.URL.Path[len("/api/v4/projects/"):]
		key = key[:2] + "/" + key[len(key)-1:]
		f.mu.Lock()
		level, ok := f.members[key]
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		write(map[string]any{"access_level": level})
	default:
		http.NotFound(w, r)
	}
}

func TestGitLab(t *testing.T) {
	fake := &fakeGitLab{members: map[string]int{"10/1": 30, "10/2": 10}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	g, err := NewGitLab(GitLabConfig{BaseURL: srv.URL, Token: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	check := func(person, repo string, want bool) {
		t.Helper()
		got, err := g.CanRead(ctx, Subject{Person: person}, repo)
		if err != nil || got != want {
			t.Errorf("CanRead(%s, %s) = %v, %v; want %v", person, repo, got, err, want)
		}
	}
	check("alice", "acme/api", true)   // developer
	check("bob", "acme/api", false)    // guest, below reporter
	check("nobody", "acme/api", false) // unknown user
	check("blocked", "acme/docs", false)
	check("bob", "acme/docs", true) // internal project
	check("alice", "acme/missing", false)

	if ok, err := g.RepoExists(ctx, "acme/api"); !ok || err != nil {
		t.Errorf("RepoExists(acme/api) = %v, %v", ok, err)
	}
	if ok, err := g.RepoExists(ctx, "acme/missing"); ok || err != nil {
		t.Errorf("RepoExists(acme/missing) = %v, %v", ok, err)
	}
}

func TestGitLabCachesPositiveAndRefreshesNegative(t *testing.T) {
	fake := &fakeGitLab{members: map[string]int{"10/1": 30}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	g, err := NewGitLab(GitLabConfig{BaseURL: srv.URL, Token: "secret", NegativeTTL: time.Nanosecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	alice := Subject{Person: "alice"}
	if ok, _ := g.CanRead(ctx, alice, "acme/api"); !ok {
		t.Fatal("alice should read acme/api")
	}
	before := fake.calls.Load()
	if ok, _ := g.CanRead(ctx, alice, "acme/api"); !ok {
		t.Fatal("cached answer lost")
	}
	if fake.calls.Load() != before {
		t.Error("positive answer was not cached")
	}

	bob := Subject{Person: "bob"}
	if ok, _ := g.CanRead(ctx, bob, "acme/api"); ok {
		t.Fatal("bob is not a member yet")
	}
	fake.setMember("10/2", 20) // bob was just added
	time.Sleep(time.Millisecond)
	if ok, _ := g.CanRead(ctx, bob, "acme/api"); !ok {
		t.Error("negative answer was not refreshed on miss")
	}
}

func TestGitLabAPIErrorPropagates(t *testing.T) {
	srv := httptest.NewServer(&fakeGitLab{})
	defer srv.Close()
	g, _ := NewGitLab(GitLabConfig{BaseURL: srv.URL, Token: "wrong"})
	if _, err := g.CanRead(context.Background(), Subject{Person: "alice"}, "acme/api"); err == nil {
		t.Fatal("want error for refused token")
	}
}

func TestGitLabResolves(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		switch q := r.URL.Query(); {
		case strings.EqualFold(r.URL.Path, "/api/v4/projects/acme/api"):
			write(map[string]any{"id": 10, "path_with_namespace": "Acme/api"})
		case r.URL.Path == "/api/v4/projects/10/repository/branches" && q.Get("search") == "^fe":
			write([]map[string]any{{"name": "feat/login"}})
		case r.URL.Path == "/api/v4/projects/10/merge_requests" && q.Get("source_branch") == "feat/merged":
			write([]map[string]any{{"iid": 4}})
		case r.URL.Path == "/api/v4/projects/10/merge_requests" && q.Get("source_branch") == "":
			write([]map[string]any{{"iid": 4}, {"iid": 12}})
		case r.URL.Path == "/api/v4/projects/10/merge_requests":
			write([]map[string]any{})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	g, err := NewGitLab(GitLabConfig{BaseURL: srv.URL, Token: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if name, err := g.RepoSpelling(ctx, "ACME/API"); err != nil || name != "Acme/api" {
		t.Fatalf("spelling %q %v", name, err)
	}
	if name, err := g.RepoSpelling(ctx, "acme/none"); err != nil || name != "" {
		t.Fatalf("unknown %q %v", name, err)
	}
	branches := g.Branches()
	if got, err := branches.(SubjectLister).Keys(ctx, "acme/api", "feat/logn"); err != nil || !slices.Equal(got, []string{"feat/login"}) {
		t.Fatalf("branches %v %v", got, err)
	}
	for name, want := range map[string]bool{"feat/merged": true, "feat/never": false} {
		if got, err := branches.(SubjectHistory).Existed(ctx, "acme/api", name); err != nil || got != want {
			t.Fatalf("existed %s: %v %v", name, got, err)
		}
	}
	if got, err := g.MergeRequests().(SubjectLister).Keys(ctx, "acme/api", "21"); err != nil || !slices.Equal(got, []string{"4", "12"}) {
		t.Fatalf("merge requests %v %v", got, err)
	}
}
