package mcp

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// TestOutputSchemas checks that every tool declares the schema of its
// structured content, an object. call checks that every answer carries
// structured content.
func TestOutputSchemas(t *testing.T) {
	cs := connect(t, Options{Helper: &stubHelper{answers: map[string]any{}}, Getenv: func(string) string { return "" },
		Ancestors: func() []int { return nil }})
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) < 11 {
		t.Fatalf("%d tools", len(tools.Tools))
	}
	for _, tool := range tools.Tools {
		schema, _ := json.Marshal(tool.OutputSchema)
		var s struct {
			Type       string         `json:"type"`
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(schema, &s); err != nil || s.Type != "object" || len(s.Properties) == 0 {
			t.Errorf("%s: output schema %s", tool.Name, schema)
		}
	}
}

// TestHistoryMarksRead checks that reading a thread's newest messages asks
// the server to mark them read for this session, and that older pages do
// not.
func TestHistoryMarksRead(t *testing.T) {
	answers := auditAnswers()
	answers["/v1/messages/"+rootID+"/thread?before=2&limit=20"] = api.MessagePage{}
	h, callTool := stubTools(t, answers)
	must(t, callTool, "barcamp_history", map[string]any{"thread": rootID})
	must(t, callTool, "barcamp_history", map[string]any{"thread": rootID, "before": 2})
	base := "GET /v1/messages/" + rootID + "/thread?"
	for _, want := range []string{base + "limit=20&mark_read=" + sessID, base + "before=2&limit=20"} {
		if !slices.Contains(h.calls, want) {
			t.Fatalf("no %s: %v", want, h.calls)
		}
	}
}

// TestSearchToolPages checks that search shows how each hit matched and
// says how to get the next hits.
func TestSearchToolPages(t *testing.T) {
	h, callTool := stubTools(t, map[string]any{
		"/v1/search?format=page&limit=1&offset=3&q=retry+budget&since=2026-09-12T00%3A00%3A00Z": api.SearchPage{
			Hits:       []api.SearchHit{{Type: "message", ID: "m1", RoomID: "r1", Snippet: "**retry budget**", Match: api.MatchPhrase}},
			NextOffset: 4,
		},
	})
	text := must(t, callTool, "barcamp_search", map[string]any{"query": "retry budget", "limit": 1, "offset": 3})
	if !strings.Contains(text, "offset=4") || !strings.Contains(text, `"match":"phrase"`) {
		t.Fatalf("search = %q (calls %v)", text, h.calls)
	}
}
