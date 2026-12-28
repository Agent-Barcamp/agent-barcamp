package mcp

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// barcamp_working_on claims its scopes and releases those it claimed before
// and no longer names, never a claim made otherwise.
func TestWorkingOnClaimsScopes(t *testing.T) {
	answers := scopeAnswers()
	const working, claims = "/v1/sessions/h-me/working-on", "/v1/sessions/h-me/claims"
	base := "/v1/sessions/" + sessID + "/responsibilities"
	at := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	held := func(id, key string, updated time.Time) api.Responsibility {
		return api.Responsibility{ID: id, Kind: api.Claims, Origin: api.OriginDeclared, WhileSession: true, UpdatedAt: updated,
			Scope: api.Scope{Kind: api.ScopePath, Repo: "acme/platform", Key: key}, Holder: api.Principal{SessionID: sessID}}
	}
	other := held("r9", "c", at)
	other.Holder = api.Principal{Person: "bob", SessionHandle: "pale-frost-97", SessionID: otherID}
	answers["POST "+working] = api.HelperWorkingOnResponse{Text: "parser rewrite"}
	// r1 was claimed here; r4 too, but declared again since; r2 by
	// barcamp_responsibility
	answers[claims] = api.HelperClaims{Claims: map[string]time.Time{"r1": at, "r4": at}}
	answers["PUT "+claims] = nil
	answers[base] = []api.Responsibility{held("r1", "a", at), held("r2", "b", at), held("r4", "d", at.Add(time.Second))}
	answers["POST "+base] = api.DeclareResponse{Responsibilities: []api.Responsibility{held("r3", "c", at)},
		Overlaps: []api.Responsibility{other}}
	answers["DELETE "+base+"/r1"] = nil
	answers["POST /v1/sessions/h-me/touch"] = api.HelperTouchResponse{Text: "- pinned note on c"}
	scope := func(key string) api.Scope { return api.Scope{Kind: api.ScopePath, Repo: "acme/platform", Key: key} }
	// check stubs the helper's and the server's answer for the named paths
	check := func(checked ...api.CheckedScope) {
		answers["POST /v1/sessions/h-me/scopes"] = api.HelperScopesResponse{Scopes: checked}
	}
	found := func(keys ...string) {
		var list []api.CheckedScope
		for _, k := range keys {
			list = append(list, api.CheckedScope{Scope: scope(k), CheckedOut: true})
		}
		check(list...)
	}
	h, callTool := stubTools(t, answers)
	workingOn := func(args map[string]any) string {
		t.Helper()
		h.calls = nil
		args["text"] = "parser rewrite"
		return must(t, callTool, "barcamp_working_on", args)
	}
	released := func() []string {
		var out []string
		for _, c := range h.calls {
			if id, ok := strings.CutPrefix(c, "DELETE "+base+"/"); ok {
				out = append(out, id)
			}
		}
		return out
	}
	remembered := func() []string {
		var out []string
		for id := range h.bodies["PUT "+claims].(api.HelperClaims).Claims {
			out = append(out, id)
		}
		slices.Sort(out)
		return out
	}

	found("b", "c")
	text := workingOn(map[string]any{"scopes": []string{"b", "c"}})
	for _, want := range []string{"parser rewrite", "Claimed c", "Released a", "pale-frost-97", "never block", "pinned note on c"} {
		if !strings.Contains(text, want) {
			t.Errorf("%q lacks %q", text, want)
		}
	}
	req := h.bodies["POST "+base].(api.DeclareRequest)
	if req.Kind != api.Claims || !req.WhileSession || len(req.Scopes) != 1 || req.Scopes[0].Key != "c" {
		t.Fatalf("declared %+v", req)
	}
	if got := released(); !slices.Equal(got, []string{"r1"}) {
		t.Fatalf("released %v", got)
	}
	if got := remembered(); !slices.Equal(got, []string{"r3"}) {
		t.Fatalf("remembered %v", got)
	}

	// without scopes no claim is looked at; an empty list releases ours
	workingOn(map[string]any{})
	if len(h.calls) != 2 {
		t.Fatalf("without scopes: %v", h.calls)
	}
	delete(h.bodies, "POST "+base)
	workingOn(map[string]any{"scopes": []string{}})
	if got := released(); !slices.Equal(got, []string{"r1"}) || h.bodies["POST "+base] != nil || len(remembered()) != 0 {
		t.Fatalf("an empty list: released %v, remembered %v", got, remembered())
	}

	// a refused scope changes no claim, not even by releasing
	check(api.CheckedScope{Scope: scope("b"), CheckedOut: true},
		api.CheckedScope{Scope: scope("pipline"), CheckedOut: true, Missing: true, Closest: "pipeline"})
	missing := "/v1/responsibilities?checks=1&key=pipline&kind=path&repo=acme%2Fplatform"
	answers[missing] = api.ScopeLookup{}
	delete(h.bodies, "PUT "+claims)
	text = workingOn(map[string]any{"scopes": []string{"b", "pipline"}})
	for _, want := range []string{"parser rewrite", "no such path", "closest match is pipeline"} {
		if !strings.Contains(text, want) {
			t.Errorf("misspelled: %q lacks %q", text, want)
		}
	}
	if len(released()) != 0 || h.bodies["POST "+base] != nil || h.bodies["PUT "+claims] != nil {
		t.Fatalf("claims changed: %v", h.calls)
	}
	// one to be created is claimed when said so, and another spelling of the
	// repository keeps a claim
	check(api.CheckedScope{Scope: api.Scope{Kind: api.ScopePath, Repo: "Acme/Platform", Key: "a"}, CheckedOut: true})
	workingOn(map[string]any{"scopes": []string{"a"}, "new": true})
	if len(released()) != 0 {
		t.Fatalf("another spelling released %v", released())
	}
	if req := h.bodies["POST "+base].(api.DeclareRequest); len(req.Scopes) != 1 {
		t.Fatalf("declared %+v", req)
	}
	delete(h.bodies, "POST "+base)

	// the text is set also when claiming fails
	answers["POST "+base] = &agent.LocalError{Status: http.StatusForbidden,
		Body: api.Error{Code: "forbidden", Message: "you may not read this repository"}}
	check(api.CheckedScope{Scope: api.Scope{Kind: api.ScopePath, Repo: "secret/x", Key: "k"}})
	answers["/v1/responsibilities?checks=1&key=k&kind=path&repo=secret%2Fx&session="+sessID] = api.ScopeLookup{}
	text = workingOn(map[string]any{"scopes": []string{"path:secret/x:k"}})
	for _, want := range []string{"parser rewrite", "may not read this repository"} {
		if !strings.Contains(text, want) {
			t.Errorf("refused: %q lacks %q", text, want)
		}
	}
	if text = workingOn(map[string]any{"scopes": []string{"tickets:A-1"}}); !strings.Contains(text, "unknown kind") {
		t.Errorf("bad scope: %q", text)
	}
	found("c")
	answers[base] = &agent.LocalError{Status: http.StatusNotFound}
	if text = workingOn(map[string]any{"scopes": []string{"c"}}); !strings.Contains(text, "parser rewrite") ||
		!strings.Contains(text, "server is older") {
		t.Errorf("older server: %q", text)
	}
	delete(answers, claims)
	if text = workingOn(map[string]any{"scopes": []string{"c"}}); !strings.Contains(text, "parser rewrite") ||
		!strings.Contains(text, "not changed") {
		t.Errorf("older helper: %q", text)
	}
}
