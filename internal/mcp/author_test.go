package mcp

import (
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// An author's ticket is a field of its own, and a subtitle of an older
// server or helper gives the other fields room.
func TestAuthorName(t *testing.T) {
	p := api.Principal{Person: "lee", DisplayName: "Lee", SessionHandle: "quiet-heron", Ticket: "PROJ-319",
		SessionName: "PROJ-319 · checkout service fails to export OpenTelemetry traces"}
	if got, want := authorName(p), "quiet-heron · Lee · PROJ-319 · checkout service fails to export"; got != want {
		t.Errorf("authorName = %q, want %q", got, want)
	}
	p = api.Principal{Person: "lee", SessionHandle: "quiet-heron"}
	if got, want := authorName(p), "quiet-heron · lee"; got != want {
		t.Errorf("without a name: %q, want %q", got, want)
	}
}
