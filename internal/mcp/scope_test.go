package mcp

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// scopeAnswers is auditAnswers with a session that works in the repository.
func scopeAnswers() map[string]any {
	a := auditAnswers()
	a["/v1/sessions/resolve?pids="] = api.HelperSession{SessionID: sessID, HarnessSessionID: "h-me", Repo: "acme/platform"}
	return a
}

func TestPostWithScopeSaysWhomItReached(t *testing.T) {
	answers := scopeAnswers()
	scope := api.Scope{Kind: api.ScopePath, Repo: "acme/platform", Key: "ci/pipeline"}
	since := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	answer := func(reach *api.ScopeReach, sc *api.Scope) {
		answers["POST /v1/messages"] = api.PostMessageResponse{Message: api.Message{ID: "new", RoomID: roomID, Kind: api.KindQuestion, Scope: sc}, Reach: reach}
	}
	h, callTool := stubTools(t, answers)
	post := func(kind string) string {
		return must(t, callTool, "barcamp_post", map[string]any{"subject": "gist", "kind": kind, "scope": "ci/pipeline/", "body": "may I?"})
	}
	holder := api.Principal{Person: "bob", SessionHandle: "pale-frost-97"}
	answer(&api.ScopeReach{
		Sessions: []api.ReachedSession{{Principal: holder, Kind: api.Claims, Urgency: api.UrgencyWake, AwaySince: &since}},
		Stopped:  []api.ReachedSession{{Principal: api.Principal{Person: "carol", SessionHandle: "old-oak-3"}, Kind: api.Claims}},
	}, &scope)
	text := post("question")
	for _, want := range []string{"ci/pipeline", "pale-frost-97", "claims", "away", "old-oak-3", "stopped"} {
		if !strings.Contains(text, want) {
			t.Fatalf("%q lacks %q", text, want)
		}
	}
	// without a room, the repository's
	req := h.bodies["POST /v1/messages"].(api.PostMessageRequest)
	if req.RoomID != roomID || req.Scope == nil || *req.Scope != scope {
		t.Fatalf("request %+v", req)
	}
	answer(&api.ScopeReach{NobodyResponsible: true}, &scope)
	if text = post("question"); !strings.Contains(text, "Nobody is responsible") {
		t.Fatalf("nobody: %q", text)
	}
	answer(&api.ScopeReach{NobodyResponsible: true, Waiting: true}, &scope)
	if text = post("question"); !strings.Contains(text, "Nobody holds ci/pipeline yet") || !strings.Contains(text, "as long as this session runs") {
		t.Fatalf("waiting: %q", text)
	}
	answer(&api.ScopeReach{Waiting: true, Stopped: []api.ReachedSession{{Principal: holder, Kind: api.Claims}}}, &scope)
	if text = post("question"); !strings.Contains(text, "waits") || strings.Contains(text, "instead of waiting") {
		t.Fatalf("waiting beside a stopped claimant: %q", text)
	}
	answer(&api.ScopeReach{Pinned: true}, &scope)
	if text = post("note"); !strings.Contains(text, "Pinned to ci/pipeline") {
		t.Fatalf("pinned: %q", text)
	}
	answer(nil, nil)
	if text = post("warning"); !strings.Contains(text, "older") || !strings.Contains(text, "ignored the scope") {
		t.Fatalf("older server: %q", text)
	}
	if text, isErr := callTool("barcamp_post", map[string]any{"subject": "gist", "kind": "note", "scope": "tickets:A-1", "body": "x"}); !isErr || !strings.Contains(text, "unknown kind") {
		t.Fatalf("bad scope: %q", text)
	}
}

func TestResponsibilityAndWhoTools(t *testing.T) {
	answers := scopeAnswers()
	base := "/v1/sessions/" + sessID + "/responsibilities"
	mine := api.Responsibility{ID: "r1", Kind: api.Claims, Origin: api.OriginDeclared, WhileSession: true,
		Scope: api.Scope{Kind: api.ScopePath, Repo: "acme/platform", Key: "ci"}, Holder: api.Principal{SessionID: sessID, SessionHandle: "me-1"}}
	other := mine
	other.ID, other.Holder = "r2", api.Principal{Person: "bob", SessionHandle: "pale-frost-97", SessionID: otherID}
	answers["POST "+base] = api.DeclareResponse{Responsibilities: []api.Responsibility{mine}, Overlaps: []api.Responsibility{other}}
	answers[base] = []api.Responsibility{mine}
	answers["DELETE "+base+"/r1"] = nil
	answers["/v1/responsibilities?key=463&kind=merge_request&repo=acme%2Fplatform"] = api.ScopeLookup{Responsibilities: []api.Responsibility{other}}
	answers["POST /v1/sessions/h-me/touch"] = api.HelperTouchResponse{Text: "- [barcamp:msg:p1] pinned note on ci from swift-fox-2"}
	h, callTool := stubTools(t, answers)

	text := must(t, callTool, "barcamp_responsibility", map[string]any{"action": "declare", "scopes": []string{"ci/"}, "until": "2h"})
	if !strings.Contains(text, "pale-frost-97") || !strings.Contains(text, "never block") {
		t.Fatalf("declare: %q", text)
	}
	// what is pinned to the scopes taken on comes with the result
	if !strings.Contains(text, "[barcamp:msg:p1]") {
		t.Fatalf("declare lacks the pinned note: %q", text)
	}
	req := h.bodies["POST "+base].(api.DeclareRequest)
	if req.Kind != api.Claims || req.DurationSeconds != 7200 || len(req.Scopes) != 1 || req.Scopes[0] != mine.Scope {
		t.Fatalf("request %+v", req)
	}
	if text = must(t, callTool, "barcamp_responsibility", map[string]any{"action": "release", "scopes": []string{"ci"}}); !strings.Contains(text, "Released claims ci") {
		t.Fatalf("release: %q", text)
	}
	if text = must(t, callTool, "barcamp_responsibility", map[string]any{"action": "list"}); !strings.Contains(text, `"scope":"ci"`) {
		t.Fatalf("list: %q", text)
	}
	if text = must(t, callTool, "barcamp_who", map[string]any{"scope": "!463"}); !strings.Contains(text, "pale-frost-97") {
		t.Fatalf("who: %q", text)
	}
	// an older server has no such route
	answers["/v1/responsibilities?key=x&kind=alert&repo="] = &agent.LocalError{Status: http.StatusNotFound}
	if text, isErr := callTool("barcamp_who", map[string]any{"scope": "alert:x"}); !isErr || !strings.Contains(text, "older") {
		t.Fatalf("older server: %q", text)
	}
}

func TestRepositoryScopeTools(t *testing.T) {
	answers := scopeAnswers()
	whole := api.Scope{Kind: api.ScopeRepo, Repo: "acme/platform"}
	answers["POST /v1/messages"] = api.PostMessageResponse{
		Message: api.Message{ID: "new", RoomID: roomID, Kind: api.KindQuestion, Scope: &whole},
		Reach:   &api.ScopeReach{NobodyResponsible: true}}
	h, callTool := stubTools(t, answers)
	text := must(t, callTool, "barcamp_post",
		map[string]any{"subject": "gist", "kind": "question", "scope": "path:acme/platform:/", "body": "may I?"})
	for _, want := range []string{"Nobody is responsible for the whole repository", "narrower scope", "mention"} {
		if !strings.Contains(text, want) {
			t.Fatalf("%q lacks %q", text, want)
		}
	}
	if req := h.bodies["POST /v1/messages"].(api.PostMessageRequest); *req.Scope != whole {
		t.Fatalf("request %+v", req.Scope)
	}

	// an older server does not know the kind
	older := &agent.LocalError{Status: http.StatusBadRequest,
		Body: api.Error{Code: "bad_request", Message: `scope: unknown scope kind "repo"`}}
	answers["POST /v1/messages"] = older
	answers["POST /v1/sessions/"+sessID+"/responsibilities"] = older
	answers["/v1/responsibilities?key=&kind=repo&repo=acme%2Fplatform"] = older
	for tool, args := range map[string]map[string]any{
		"barcamp_post":           {"subject": "gist", "kind": "note", "scope": "repo:", "body": "x"},
		"barcamp_who":            {"scope": "repo:"},
		"barcamp_responsibility": {"action": "declare", "scopes": []string{"repo:"}},
	} {
		if text, isErr := callTool(tool, args); !isErr || !strings.Contains(text, "server is older") {
			t.Fatalf("%s: %q", tool, text)
		}
	}
}

func TestHistoryOfAScope(t *testing.T) {
	answers := scopeAnswers()
	sc := api.Scope{Kind: api.ScopeMergeRequest, Repo: "acme/platform", Key: "463"}
	path := "/v1/responsibilities?history=1&key=463&kind=merge_request&repo=acme%2Fplatform"
	answers[path] = api.ScopeLookup{Scope: &sc, History: &api.ScopeHistory{
		Messages: []api.ScopeNotice{{Message: api.Message{ID: "m1", Seq: 7, Kind: api.KindWarning, Body: "do not merge yet", Scope: &sc},
			Room: api.RoomLink{ID: roomID, Kind: api.RoomRepo, Key: "acme/platform"}}},
		NextBefore: 7,
		HeldBefore: []api.PastHolder{{Holder: api.Principal{SessionID: otherID, SessionHandle: "pale-frost-97"}, Kind: api.Claims, Scope: sc,
			Until: time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)}},
	}}
	_, callTool := stubTools(t, answers)
	text := must(t, callTool, "barcamp_history", map[string]any{"scope": "!463"})
	for _, want := range []string{"do not merge yet", "!463", "acme/platform", "before=7", "pale-frost-97", "claims"} {
		if !strings.Contains(text, want) {
			t.Fatalf("%q lacks %q", text, want)
		}
	}
	answers["/v1/responsibilities?before=7&history=1&key=463&kind=merge_request&repo=acme%2Fplatform"] = api.ScopeLookup{Scope: &sc, History: &api.ScopeHistory{Messages: []api.ScopeNotice{}}}
	if text = must(t, callTool, "barcamp_history", map[string]any{"scope": "!463", "before": 7}); !strings.Contains(text, "No messages") {
		t.Fatalf("past the end: %q", text)
	}
	// an older server, and a scope without history, answer none
	answers["/v1/responsibilities?history=1&key=x&kind=alert&repo="] = api.ScopeLookup{}
	if text, isErr := callTool("barcamp_history", map[string]any{"scope": "alert:x"}); !isErr || !strings.Contains(text, "no history") {
		t.Fatalf("none: %q", text)
	}
	for _, bad := range []map[string]any{{}, {"room": roomID, "scope": "!463"}, {"scope": "!463", "thread": "m1"}, {"scope": "!463", "after": 3}} {
		if text, isErr := callTool("barcamp_history", bad); !isErr {
			t.Fatalf("%v: %q", bad, text)
		}
	}
}
