package mcp

import (
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// A question, warning or note needs a recipient: a room alone reaches
// nobody, and the refusal says how to name a scope.
func TestPostNeedsARecipient(t *testing.T) {
	answers := auditAnswers()
	answers["/v1/rooms?scope=all"] = append(answers["/v1/rooms?scope=all"].([]api.Room),
		api.Room{ID: "r-task", Kind: api.RoomTask, Key: "ACME-7"})
	h, callTool := stubTools(t, answers)
	for room, suggestion := range map[string]string{
		"#platform":   `scope="repo:acme/platform"`,
		"task:ACME-7": `scope="ticket:ACME-7"`,
		"general":     "incident:<name>",
		"":            "scope",
	} {
		for _, kind := range []string{"question", "warning", "note"} {
			args := map[string]any{"subject": "gist", "kind": kind, "body": "x"}
			if room != "" {
				args["room"] = room
			}
			text, isErr := callTool("barcamp_post", args)
			if !isErr || !strings.Contains(text, "needs a recipient") || !strings.Contains(text, suggestion) {
				t.Fatalf("%s to %q: %q", kind, room, text)
			}
		}
	}
	if _, posted := h.bodies["POST /v1/messages"]; posted {
		t.Fatal("posted without a recipient")
	}
	for name, args := range map[string]map[string]any{
		"mentions":            {"kind": "question", "room": "#platform", "mentions": []string{otherID}},
		"a session":           {"kind": "note", "session": otherID},
		"a thread":            {"kind": "note", "room": "#platform", "thread": rootID},
		"a thread link":       {"kind": "warning", "room": site + "/rooms/" + roomID + "?thread=" + rootID},
		"a direct room":       {"kind": "note", "room": "r-dm"},
		"an answer in a room": {"kind": "answer", "room": "#platform"},
	} {
		args["subject"], args["body"] = "gist", "x"
		if text, isErr := callTool("barcamp_post", args); isErr {
			t.Fatalf("%s: %q", name, text)
		}
	}
}
