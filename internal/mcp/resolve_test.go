package mcp

import (
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

func checkedAnswers(c api.CheckedScope) map[string]any {
	a := scopeAnswers()
	a["/v1/sessions/resolve?pids="] = api.HelperSession{SessionID: sessID, HarnessSessionID: "h-me", Repo: "acme/platform"}
	a["POST /v1/sessions/h-me/scopes"] = api.HelperScopesResponse{Scopes: []api.CheckedScope{c}}
	return a
}

func TestMissingPath(t *testing.T) {
	sc := api.Scope{Kind: api.ScopePath, Repo: "acme/platform", Key: "ci/pipline"}
	answers := checkedAnswers(api.CheckedScope{Scope: sc, CheckedOut: true, Missing: true, Closest: "ci/pipeline"})
	lookup := "/v1/responsibilities?checks=1&key=ci%2Fpipline&kind=path&repo=acme%2Fplatform"
	held := api.Responsibility{ID: "r", Kind: api.Claims, Scope: api.Scope{Kind: api.ScopePath, Repo: "acme/platform", Key: "ci"}}
	// a claim on a directory above does not make every name below it a file
	answers[lookup] = api.ScopeLookup{Scope: &sc, Responsibilities: []api.Responsibility{held}}
	h, callTool := stubTools(t, answers)
	for tool, args := range map[string]map[string]any{
		"barcamp_post":           {"subject": "gist", "kind": "warning", "scope": "ci/pipline", "body": "x"},
		"barcamp_who":            {"scope": "ci/pipline"},
		"barcamp_responsibility": {"action": "declare", "scopes": []string{"ci/pipline"}},
	} {
		text, isErr := callTool(tool, args)
		if !isErr || !strings.Contains(text, "no such path") || !strings.Contains(text, "closest match is ci/pipeline") {
			t.Fatalf("%s: %q", tool, text)
		}
	}
	for _, call := range h.calls {
		if strings.HasPrefix(call, "POST /v1/messages") || strings.HasSuffix(call, "/responsibilities") {
			t.Fatalf("a refused scope was used: %s", call)
		}
	}
	// somebody holds the file itself
	held.Scope = sc
	answers[lookup] = api.ScopeLookup{Scope: &sc, Responsibilities: []api.Responsibility{held}}
	must(t, callTool, "barcamp_who", map[string]any{"scope": "ci/pipline"})
}

func TestUnverifiedAndRelease(t *testing.T) {
	sc := api.Scope{Kind: api.ScopePath, Repo: "acme/web", Key: "a.ts"}
	answers := checkedAnswers(api.CheckedScope{Scope: sc})
	answers["/v1/responsibilities?checks=1&key=a.ts&kind=path&repo=acme%2Fweb&session="+sessID] = api.ScopeLookup{Scope: &sc}
	base := "/v1/sessions/" + sessID + "/responsibilities"
	answers[base] = []api.Responsibility{{ID: "r1", Kind: api.Claims, Scope: sc}}
	answers["DELETE "+base+"/r1"] = nil
	_, callTool := stubTools(t, answers)
	if text := must(t, callTool, "barcamp_who", map[string]any{"scope": "path:acme/web:a.ts"}); !strings.Contains(text, "Not verified") {
		t.Fatalf("who: %q", text)
	}
	// release needs no lookup, so it works for what no longer resolves
	if text := must(t, callTool, "barcamp_responsibility", map[string]any{"action": "release", "scopes": []string{"path:acme/web:a.ts"}}); !strings.Contains(text, "Released") {
		t.Fatalf("release: %q", text)
	}
}
