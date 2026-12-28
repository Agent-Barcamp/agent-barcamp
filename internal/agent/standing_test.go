package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/redact"
)

func (x touching) eventuallyHolds(t *testing.T, want ...string) {
	t.Helper()
	eventually(t, "holding "+strings.Join(want, "; "), func() bool { return slices.Equal(x.holds(t), want) })
}

// The helper reports the branch and ticket its attributes show, at
// registration and as they change, and nothing for a private session.
func TestStandingScopes(t *testing.T) {
	x := newTouching(t)
	ctx := context.Background()
	// newTouching saw the branch and repository held from registration
	if err := os.WriteFile(filepath.Join(x.h.agent.cfg.Paths.Config, settingsFile), []byte(`{"attributes":[
		{"name":"branch","source":{"type":"git_branch"}},
		{"name":"ticket","source":{"type":"branch_regex","pattern":"[A-Z]+-[0-9]+"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, x.repo, "symbolic-ref", "HEAD", "refs/heads/feat/ACME-7-login")
	x.h.agent.heartbeat(ctx)
	x.eventuallyHolds(t, "branch acme/api feat/ACME-7-login", "repo acme/api ", "ticket  ACME-7")

	// the default branch is not reported; the ticket of a shared one would be
	gitIn(t, x.repo, "symbolic-ref", "HEAD", "refs/heads/main")
	x.h.agent.heartbeat(ctx)
	x.eventuallyHolds(t, "repo acme/api ")
	// touching it records it as before
	x.touch(t, api.HelperTouchRequest{Publish: true})
	x.eventuallyHolds(t, "branch acme/api main", "repo acme/api ")
	gitIn(t, x.repo, "symbolic-ref", "HEAD", "refs/heads/feat/ACME-7-login")
	x.h.agent.heartbeat(ctx)
	x.eventuallyHolds(t, "branch acme/api feat/ACME-7-login", "branch acme/api main", "repo acme/api ", "ticket  ACME-7")

	private := func(on bool) {
		t.Helper()
		if err := x.h.local.Do(ctx, "POST", "/v1/sessions/a-1/private", api.HelperPrivateRequest{Private: on}, nil); err != nil {
			t.Fatal(err)
		}
		x.h.agent.heartbeat(ctx)
	}
	private(true)
	x.eventuallyHolds(t)
	private(false)
	x.eventuallyHolds(t, "branch acme/api feat/ACME-7-login", "repo acme/api ", "ticket  ACME-7")
}

func TestStandingScopesKeepTheSwitches(t *testing.T) {
	redactor, err := redact.New(redact.Options{})
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{}
	a.mem.redactor = redactor
	spec := func(name string, typ api.SourceType) localAttribute {
		s := api.AttributeSource{Type: typ}
		return localAttribute{AttributeSpec: api.AttributeSpec{Name: name, Source: s}, Source: localSource{AttributeSource: s}}
	}
	cfg := sessionConfig{attributes: []localAttribute{spec("head", api.SourceGitBranch), spec("ticket", api.SourceBranchRegex),
		spec("review", api.SourceChangeRequest)}}
	attrs := []api.Attribute{{Name: "head", Value: "fea"}, {Name: "ticket", Value: "ACME-7"},
		{Name: "review", Value: "https://git.example.org/acme/api/-/merge_requests/12"}}
	refs := func(off map[api.SourceType]bool, branch string, attrs []api.Attribute) []string {
		var out []string
		for _, sc := range a.standingScopes(cfg, off, "acme/api", branch, attrs) {
			out = append(out, sc.Ref("acme/api"))
		}
		return out
	}
	// the branch as checked out, not as the attribute cuts it
	if got := refs(nil, "feat/x", attrs); !slices.Equal(got, []string{"branch:feat/x", "ticket:ACME-7", "!12"}) {
		t.Fatalf("all shown: %v", got)
	}
	if got := refs(map[api.SourceType]bool{api.SourceGitBranch: true}, "feat/x", attrs); !slices.Equal(got, []string{"ticket:ACME-7", "!12"}) {
		t.Fatalf("git_branch off: %v", got)
	}
	owner := slices.Clone(attrs)
	for i := range owner {
		owner[i].Visibility = api.VisibleToOwner
	}
	if got := refs(nil, "feat/x", owner); got != nil {
		t.Fatalf("for the owner only: %v", got)
	}
	secret := "ghp_" + "R2u9TqLxZ4mWc7VbN1sKd8FhJ3pQy6AeG5iO"
	if got := refs(nil, "fix/"+secret, attrs[:1]); got != nil {
		t.Fatalf("a secret in the branch: %v", got)
	}
}

// The default branch is not held: a question about it would wake everybody
// on it.
func TestDefaultBranch(t *testing.T) {
	repo := gitRepo(t, "git@git.example.org:acme/api.git", "main")
	ctx := context.Background()
	check := func(want bool, branches ...string) {
		t.Helper()
		for _, b := range branches {
			if got := isDefaultBranch(ctx, repo, b); got != want {
				t.Errorf("%s: default %v, want %v", b, got, want)
			}
		}
	}
	// without origin/HEAD, the usual names
	check(true, "main", "master")
	check(false, "develop", "feat/x")
	gitIn(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/develop")
	check(true, "develop")
	check(false, "main", "master")
}
