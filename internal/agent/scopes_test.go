package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

func writeIn(t *testing.T, root string, files ...string) {
	t.Helper()
	for _, f := range files {
		p := filepath.Join(root, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCheckScope(t *testing.T) {
	repo := gitRepo(t, "git@git.example.org:acme/api.git", "feat/login")
	writeIn(t, repo, "README.md", "ci/pipeline/a.yml", "ci/README.md", "ci/gone.yml", "internal/server/server.go")
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.org", "commit", "-qm", "init")
	gitIn(t, repo, "branch", "fix/local")
	writeIn(t, repo, "untracked.txt")
	if err := os.Remove(filepath.Join(repo, "ci/gone.yml")); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	writeIn(t, outside, "secret")
	link := func(from, to string) {
		t.Helper()
		if err := os.Symlink(from, filepath.Join(repo, to)); err != nil {
			t.Fatal(err)
		}
	}
	link(outside, "out")
	link(filepath.Join(outside, "secret"), "outfile")
	link(filepath.Join(outside, "nothing"), "dangling")
	link("ci/pipeline", "pipes")

	trees := []checkout{{repo, "acme/api"}}
	path := func(cwd, key string, create bool) api.CheckedScope {
		t.Helper()
		return checkScope(context.Background(), trees, filepath.Join(repo, cwd),
			api.Scope{Kind: api.ScopePath, Repo: "Acme/API", Key: key}, create)
	}
	for _, c := range []struct {
		cwd, key string
		create   bool
		want     string // the key, "" when missing
		closest  string
	}{
		{key: "README.md", want: "README.md"},
		{key: "ci/pipeline", want: "ci/pipeline"},
		{key: "untracked.txt", want: "untracked.txt"},
		{key: "ci/gone.yml", want: "ci/gone.yml"},                        // deleted, in HEAD
		{cwd: "ci", key: "pipeline/a.yml", want: "ci/pipeline/a.yml"},    // from the current directory
		{cwd: "ci", key: "README.md", want: "README.md"},                 // the root comes first
		{cwd: "ci", key: "ci/pipeline/a.yml", want: "ci/pipeline/a.yml"}, // from the root
		{key: "pipes/a.yml", want: "ci/pipeline/a.yml"},                  // as a touch records it
		{key: "readme.md", closest: "README.md"},                         // the case matters
		{key: "ci/pipline/a.yml", closest: "ci/pipeline/a.yml"},          // a typo
		{key: "server.go", closest: "internal/server/server.go"},         // elsewhere
		{key: "nothing/at/all"},
		{key: "ci/new.yml", create: true, want: "ci/new.yml"},
		{cwd: "ci", key: "pipeline/new.yml", create: true, want: "ci/pipeline/new.yml"},
		{cwd: "ci", key: "new.yml", create: true, want: "new.yml"},
		{key: "pipes/new.yml", create: true, want: "ci/pipeline/new.yml"},
	} {
		got := path(c.cwd, c.key, c.create)
		if got.Problem != "" || got.Scope.Repo != "acme/api" || !got.CheckedOut || got.Missing != (c.want == "") ||
			c.want != "" && got.Scope.Key != c.want || got.Closest != c.closest {
			t.Errorf("%+v: %+v", c, got)
		}
	}
	for _, key := range []string{"out/secret", "out", "outfile", "dangling", "out/new"} {
		if got := path("", key, true); got.Problem == "" {
			t.Errorf("%s leaves the repository: %+v", key, got)
		}
	}
	if got := path("", "~/notes", false); got.Problem == "" {
		t.Errorf("home: %+v", got)
	}

	branch := func(name string) api.CheckedScope {
		return checkScope(context.Background(), trees, repo, api.Scope{Kind: api.ScopeBranch, Repo: "acme/api", Key: name}, false)
	}
	for _, name := range []string{"feat/login", "fix/local"} {
		if got := branch(name); !got.Local {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if got := branch("Fix/local"); got.Local || got.Closest != "fix/local" {
		t.Errorf("case: %+v", got)
	}
	other := checkScope(context.Background(), trees, repo, api.Scope{Kind: api.ScopePath, Repo: "acme/web", Key: "x"}, false)
	if other.CheckedOut || other.Missing || other.Scope.Key != "x" {
		t.Errorf("another repository: %+v", other)
	}
}

// The helper checks a scope against the checkout of the session and against
// the other ones it changed files in.
func TestResolveScopesOfTouchedCheckouts(t *testing.T) {
	x := newTouching(t)
	other := gitRepo(t, "git@git.example.org:acme/web.git", "main")
	writeIn(t, other, "src/app.ts")
	check := func() api.CheckedScope {
		t.Helper()
		var out api.HelperScopesResponse
		req := api.HelperScopesRequest{Scopes: []api.Scope{{Kind: api.ScopePath, Repo: "acme/web", Key: "src/app.ts"}}}
		if err := x.h.local.Do(context.Background(), "POST", "/v1/sessions/a-1/scopes", req, &out); err != nil {
			t.Fatal(err)
		}
		return out.Scopes[0]
	}
	if got := check(); got.CheckedOut {
		t.Fatalf("before an edit there: %+v", got)
	}
	x.touch(t, api.HelperTouchRequest{Paths: []string{filepath.Join(other, "src/app.ts")}})
	if got := check(); !got.CheckedOut || got.Missing {
		t.Fatalf("after an edit there: %+v", got)
	}
}
