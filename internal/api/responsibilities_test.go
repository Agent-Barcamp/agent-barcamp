package api

import (
	"strings"
	"testing"
)

func TestNormalizeScope(t *testing.T) {
	for _, c := range []struct {
		in   Scope
		want Scope
		ok   bool
	}{
		{Scope{ScopePath, "/acme/api/", "ci/pipeline/"}, Scope{ScopePath, "acme/api", "ci/pipeline"}, true},
		{Scope{ScopePath, "acme/api", "a b/c.yml"}, Scope{ScopePath, "acme/api", "a b/c.yml"}, true},
		{Scope{ScopePath, "acme/api", "/etc/passwd"}, Scope{}, false},
		{Scope{ScopePath, "acme/api", "a/../b"}, Scope{}, false},
		{Scope{ScopePath, "acme/api", ".."}, Scope{}, false},
		{Scope{ScopePath, "acme/api", "./a"}, Scope{}, false},
		{Scope{ScopePath, "acme/api", "a//b"}, Scope{}, false},
		{Scope{ScopePath, "acme/api", "."}, Scope{}, false},
		{Scope{ScopePath, "acme/api", ""}, Scope{}, false},
		{Scope{ScopePath, "", "a"}, Scope{}, false},
		{Scope{ScopePath, "acme/api", "a\nb"}, Scope{}, false},
		{Scope{ScopePath, "acme/api", strings.Repeat("a", MaxScopeKey+1)}, Scope{}, false},
		{Scope{ScopeTicket, "acme/api", "PROJ-1"}, Scope{}, false},
		{Scope{ScopeTicket, "", " PROJ-1 "}, Scope{ScopeTicket, "", "PROJ-1"}, true},
		{Scope{ScopeMergeRequest, "acme/api", "!463"}, Scope{ScopeMergeRequest, "acme/api", "463"}, true},
		{Scope{ScopeMergeRequest, "acme/api", "x"}, Scope{}, false},
		{Scope{ScopeBranch, "acme/api", "feat/a b"}, Scope{}, false},
		{Scope{ScopeAlert, "", "DiskFull"}, Scope{ScopeAlert, "", "DiskFull"}, true},
		{Scope{ScopeRepo, "/acme/api/", ""}, Scope{ScopeRepo, "acme/api", ""}, true},
		{Scope{ScopeRepo, "", ""}, Scope{}, false},
		{Scope{ScopeRepo, "acme/api", "x"}, Scope{}, false},
		{Scope{"other", "", "x"}, Scope{}, false},
	} {
		got, err := c.in.Normalize()
		if (err == nil) != c.ok || c.ok && got != c.want {
			t.Errorf("Normalize(%+v) = %+v, %v; want %+v ok=%v", c.in, got, err, c.want, c.ok)
		}
	}
}

// Agents write scopes as one string, with their repository as the default,
// and Ref writes them the same way.
func TestParseScope(t *testing.T) {
	const repo = "acme/api"
	for text, want := range map[string]Scope{
		"ci/pipeline/":              {Kind: ScopePath, Repo: repo, Key: "ci/pipeline"},
		"path:ci/pipeline":          {Kind: ScopePath, Repo: repo, Key: "ci/pipeline"},
		"path:acme/web:src/a.ts":    {Kind: ScopePath, Repo: "acme/web", Key: "src/a.ts"},
		"!463":                      {Kind: ScopeMergeRequest, Repo: repo, Key: "463"},
		"mr:463":                    {Kind: ScopeMergeRequest, Repo: repo, Key: "463"},
		"merge_request:acme/web:7":  {Kind: ScopeMergeRequest, Repo: "acme/web", Key: "7"},
		"branch:feat/x":             {Kind: ScopeBranch, Repo: repo, Key: "feat/x"},
		"ticket:ACME-1":             {Kind: ScopeTicket, Key: "ACME-1"},
		"alert:KubePodCrashLooping": {Kind: ScopeAlert, Key: "KubePodCrashLooping"},
		"incident:42":               {Kind: ScopeIncident, Key: "42"},
		"repo:acme/web":             {Kind: ScopeRepo, Repo: "acme/web"},
		"repo:":                     {Kind: ScopeRepo, Repo: repo},
		"path:acme/web:/":           {Kind: ScopeRepo, Repo: "acme/web"},
		"path:acme/web:.":           {Kind: ScopeRepo, Repo: "acme/web"},
		"path:/":                    {Kind: ScopeRepo, Repo: repo},
		"path:.":                    {Kind: ScopeRepo, Repo: repo},
	} {
		got, err := ParseScope(text, repo)
		if err != nil || got != want {
			t.Errorf("%q: %+v %v", text, got, err)
		}
		if again, err := ParseScope(got.Ref(repo), repo); err != nil || again != got {
			t.Errorf("%q written as %q: %+v %v", text, got.Ref(repo), again, err)
		}
	}
	colon := Scope{Kind: ScopePath, Repo: repo, Key: "a:b"}
	if got, err := ParseScope(colon.Ref(repo), repo); err != nil || got != colon {
		t.Errorf("colon: %q %+v %v", colon.Ref(repo), got, err)
	}
	for _, bad := range []string{"", "tickets:ACME-1", "/etc/passwd", "path:../x", "mr:abc", ".", "/", "path:acme/web:", "repo:acme/web:x"} {
		if got, err := ParseScope(bad, repo); err == nil {
			t.Errorf("%q: %+v", bad, got)
		}
	}
	if _, err := ParseScope("ci/x", ""); err == nil {
		t.Error("a path without a repository")
	}
}
