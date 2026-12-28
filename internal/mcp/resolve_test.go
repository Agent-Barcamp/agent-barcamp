package mcp

import (
	"net/url"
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

// A room keyed as the Git remote writes the repository is the scope's, also
// when the provider writes it otherwise.
func TestPostByScopeFindsItsRoom(t *testing.T) {
	spelled := api.Scope{Kind: api.ScopeMergeRequest, Repo: "Acme/Platform", Key: "12"}
	own := api.Room{ID: roomID, Kind: api.RoomRepo, Key: "acme/platform"}
	stray := api.Room{ID: otherID, Kind: api.RoomRepo, Key: "Acme/Platform"}
	other := api.Room{ID: otherID, Kind: api.RoomRepo, Key: "acme/web"}
	for _, c := range []struct {
		name, repo, want string
		rooms            []api.Room
	}{
		{"own room", "Acme/Platform", own.ID, []api.Room{own}},
		{"own room before another spelling", "Acme/Platform", own.ID, []api.Room{stray, own}},
		{"other repository", "Acme/Web", other.ID, []api.Room{own, other}},
	} {
		sc := spelled
		sc.Repo = c.repo
		answers := checkedAnswers(api.CheckedScope{Scope: sc, CheckedOut: true})
		query := "/v1/responsibilities?checks=1&key=12&kind=merge_request&repo=" + url.QueryEscape(c.repo)
		// only another repository's lookup names the session
		answers[query], answers[query+"&session="+sessID] = api.ScopeLookup{Scope: &sc}, api.ScopeLookup{Scope: &sc}
		answers["/v1/rooms?scope=all"] = c.rooms
		answers["POST /v1/messages"] = api.PostMessageResponse{
			Message: api.Message{ID: "new", RoomID: c.want, Kind: api.KindWarning, Scope: &sc},
			Reach:   &api.ScopeReach{NobodyResponsible: true}}
		h, callTool := stubTools(t, answers)
		text := must(t, callTool, "barcamp_post",
			map[string]any{"subject": "gist", "kind": "warning", "scope": "merge_request:" + c.repo + ":12", "body": "x"})
		if got := h.bodies["POST /v1/messages"].(api.PostMessageRequest).RoomID; got != c.want {
			t.Errorf("%s: room %s, want %s", c.name, got, c.want)
		}
		if c.want == own.ID && !strings.Contains(text, "responsible for !12") {
			t.Errorf("%s: %q", c.name, text)
		}
	}
}
