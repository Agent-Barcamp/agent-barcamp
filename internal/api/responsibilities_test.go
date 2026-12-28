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
		{Scope{"other", "", "x"}, Scope{}, false},
	} {
		got, err := c.in.Normalize()
		if (err == nil) != c.ok || c.ok && got != c.want {
			t.Errorf("Normalize(%+v) = %+v, %v; want %+v ok=%v", c.in, got, err, c.want, c.ok)
		}
	}
}
