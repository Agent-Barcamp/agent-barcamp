package store

import (
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// Subagent entries keep their marker in the text search and the scanners
// see, as they did when the marker was part of the content.
func TestTurnTextMarksSubagents(t *testing.T) {
	got := TurnText([]api.TranscriptEntry{
		{Role: "user", Content: "review the change"},
		{Role: "assistant", Content: "no findings", Subagent: "agent-x1"},
	})
	if want := "user: review the change\nassistant: [subagent agent-x1] no findings"; got != want {
		t.Fatalf("TurnText = %q, want %q", got, want)
	}
}
