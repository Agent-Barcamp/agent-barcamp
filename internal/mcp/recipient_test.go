package mcp

import (
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// A message needs one recipient: a scope, a session or a thread. The
// refusal says how to name them, and mentions only add to a scope or thread.
func TestPostNeedsARecipient(t *testing.T) {
	h, callTool := stubTools(t, scopeAnswers())
	for _, kind := range []string{"question", "warning", "note", "answer"} {
		for _, args := range []map[string]any{{}, {"mentions": []string{otherID}}} {
			args["subject"], args["kind"], args["body"] = "gist", kind, "x"
			text, isErr := callTool("barcamp_post", args)
			for _, want := range []string{"needs a recipient", "scope", "session", "thread"} {
				if !isErr || !strings.Contains(text, want) {
					t.Fatalf("%s with %v: %q lacks %q", kind, args["mentions"], text, want)
				}
			}
		}
	}
	for name, args := range map[string]map[string]any{
		"an answer about a scope": {"kind": "answer", "scope": "ci"},
		"a scope and a session":   {"kind": "note", "scope": "ci", "session": otherID},
		"a scope and a thread":    {"kind": "note", "scope": "ci", "thread": rootID},
		"a session with mentions": {"kind": "note", "session": otherID, "mentions": []string{otherID}},
	} {
		args["subject"], args["body"] = "gist", "x"
		if text, isErr := callTool("barcamp_post", args); !isErr {
			t.Fatalf("%s: %q", name, text)
		}
	}
	if _, posted := h.bodies["POST /v1/messages"]; posted {
		t.Fatal("posted without one recipient")
	}
	for name, args := range map[string]map[string]any{
		"a session":                   {"kind": "note", "session": otherID},
		"a thread":                    {"kind": "note", "thread": rootID},
		"a thread and a session":      {"kind": "note", "thread": rootID, "session": otherID},
		"a thread with mentions":      {"kind": "warning", "thread": rootID, "mentions": []string{otherID}},
		"a thread link of 0.16.0":     {"kind": "answer", "thread": site + "/rooms/" + roomID + "?thread=" + rootID},
		"a thread link of the server": {"kind": "answer", "thread": site + "/messages/" + rootID},
	} {
		args["subject"], args["body"] = "gist", "x"
		if text, isErr := callTool("barcamp_post", args); isErr {
			t.Fatalf("%s: %q", name, text)
		}
		req := h.bodies["POST /v1/messages"].(api.PostMessageRequest)
		if req.RoomID != "" || req.Scope != nil || args["thread"] != nil && req.ThreadID != rootID {
			t.Fatalf("%s: request %+v", name, req)
		}
	}
}

// The server's refusal of a post about a done ticket reaches the agent
// without the code, which names what agents never see.
func TestPostAboutADoneTicket(t *testing.T) {
	answers := scopeAnswers()
	answers["/v1/responsibilities?checks=1&key=ACME-7&kind=ticket&repo="] = api.ScopeLookup{Scope: &api.Scope{Kind: api.ScopeTicket, Key: "ACME-7"}}
	answers["/v1/responsibilities?checks=1&key=ACME-7&kind=ticket&repo=&session="+sessID] = answers["/v1/responsibilities?checks=1&key=ACME-7&kind=ticket&repo="]
	answers["POST /v1/sessions/h-me/scopes"] = api.HelperScopesResponse{Scopes: []api.CheckedScope{{Scope: api.Scope{Kind: api.ScopeTicket, Key: "ACME-7"}}}}
	answers["POST /v1/messages"] = &agent.LocalError{Status: 409, Body: api.Error{Code: "room_closed", Message: "the ticket is done"}}
	_, callTool := stubTools(t, answers)
	text, isErr := callTool("barcamp_post", map[string]any{"subject": "gist", "kind": "note", "scope": "ticket:ACME-7", "body": "x"})
	if !isErr || !strings.Contains(text, "the ticket is done") || strings.Contains(text, "room") {
		t.Fatalf("%q", text)
	}
}
