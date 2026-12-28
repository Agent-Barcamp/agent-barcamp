package mcp

import (
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

func TestPostToStoppedSessionSaysSo(t *testing.T) {
	answers := scopeAnswers()
	since := time.Date(2026, 12, 10, 8, 5, 0, 0, time.UTC)
	answers["POST /v1/messages"] = api.PostMessageResponse{Message: api.Message{ID: "new", RoomID: roomID, Kind: api.KindQuestion},
		Reach: &api.ScopeReach{Stopped: []api.ReachedSession{{Principal: api.Principal{SessionID: otherID, SessionHandle: "old-oak-3"}, StoppedSince: &since}}}}
	answers["/v1/sessions/"+otherID] = api.Session{ID: otherID, State: api.StateEnded}
	_, callTool := stubTools(t, answers)
	for name, to := range map[string]map[string]any{
		"direct":  {"session": otherID},
		"mention": {"room": "general", "mentions": []string{otherID}},
	} {
		args := map[string]any{"subject": "gist", "kind": "question", "body": "may I?"}
		for k, v := range to {
			args[k] = v
		}
		text := must(t, callTool, "barcamp_post", args)
		for _, want := range []string{"old-oak-3", "stopped since 2026-12-10 08:05 UTC", "not delivered"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: %q lacks %q", name, text, want)
			}
		}
		if strings.Contains(text, "It wakes") || strings.Count(text, "stopped") != 1 {
			t.Errorf("%s: %q", name, text)
		}
	}
}

func TestInboxSaysSentWhileStopped(t *testing.T) {
	answers := scopeAnswers()
	until := time.Date(2026, 12, 10, 14, 11, 0, 0, time.UTC)
	answers["/v1/inbox?session="+sessID] = api.Inbox{Count: 1, Items: []api.InboxItem{{ID: "q", Type: api.InboxQuestion,
		CreatedAt: until.Add(-time.Hour), Room: &api.RoomLink{ID: roomID, Kind: api.RoomGeneral, Key: "general"}, StoppedUntil: &until}}}
	_, callTool := stubTools(t, answers)
	if text := must(t, callTool, "barcamp_inbox", map[string]any{}); !strings.Contains(text, `"stopped_until":"2026-12-10T14:11:00Z"`) {
		t.Fatalf("%q", text)
	}
}
