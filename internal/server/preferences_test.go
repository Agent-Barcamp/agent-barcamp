package server

import (
	"net/http"
	"slices"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// TestPreferences checks a person's permanent opt-outs: with memory off no
// turn of theirs is stored, with chat off their sessions join no rooms,
// appear nowhere and get no messages; every registration carries the
// preferences.
func TestPreferences(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	bob := r.client(t, "dev:bob:acme-devs")

	var p api.Preferences
	alice.must(http.StatusOK, "GET", "/api/v1/me/preferences", nil, &p)
	if p != (api.Preferences{Memory: api.PreferenceOn, Chat: api.PreferenceOn}) {
		t.Fatalf("default preferences %+v", p)
	}
	before := alice.registerWorkingOn("a0", "acme/api", "before")
	if before.Preferences == nil || before.Preferences.Chat != api.PreferenceOn {
		t.Fatalf("registration preferences %+v", before.Preferences)
	}

	// memory off: uploads are refused and nothing is stored
	alice.must(http.StatusOK, "PUT", "/api/v1/me/preferences", api.Preferences{Memory: api.PreferenceOff}, &p)
	if p != (api.Preferences{Memory: api.PreferenceOff, Chat: api.PreferenceOn}) {
		t.Fatalf("after memory off %+v", p)
	}
	var e api.Error
	if code := alice.do("PUT", turnPath(before.Session.ID, 1), turnBody(1, te("x", "hello")), &e); code != http.StatusConflict ||
		e.Code != "memory_off" {
		t.Fatalf("upload with memory off: %d %+v", code, e)
	}
	var turns []api.Turn
	alice.must(http.StatusOK, "GET", turnsPath(before.Session.ID), nil, &turns)
	if len(turns) != 0 {
		t.Fatalf("stored turns %+v", turns)
	}

	// chat off: nothing reaches the sessions, open or new
	alice.must(http.StatusOK, "PUT", "/api/v1/me/preferences", api.Preferences{Chat: api.PreferenceOff}, &p)
	if p != (api.Preferences{Memory: api.PreferenceOff, Chat: api.PreferenceOff}) {
		t.Fatalf("after chat off %+v", p)
	}
	res := alice.registerWorkingOn("a1", "acme/api", "quiet")
	if res.Preferences == nil || res.Preferences.Chat != api.PreferenceOff {
		t.Fatalf("registration with chat off %+v", res)
	}
	settle(r)
	var ps []api.Presence
	bob.must(http.StatusOK, "GET", "/api/v1/presence?repo=acme/api", nil, &ps)
	if len(ps) != 0 {
		t.Fatalf("presence of a chat-off person %+v", ps)
	}
	b := bob.registerWorkingOn("b1", "acme/api", "x").Session.ID
	if code := bob.do("POST", "/api/v1/messages", api.PostMessageRequest{SessionID: b, ToSessionID: res.Session.ID,
		Kind: api.KindQuestion, Body: "there?"}, &e); code != http.StatusConflict || e.Code != "chat_off" {
		t.Fatalf("message to a chat-off session: %d %+v", code, e)
	}
	m := bob.post(api.PostMessageRequest{SessionID: b, Scope: new(repoScope("acme/api")), Kind: api.KindWarning, Body: "fyi"})
	if got := deliveriesOf(t, r, m.ID); len(got) != 0 {
		t.Fatalf("deliveries to a chat-off person %+v", got)
	}

	// back on: the next registration is reached again
	alice.must(http.StatusOK, "PUT", "/api/v1/me/preferences", api.Preferences{Memory: api.PreferenceOn, Chat: api.PreferenceOn}, &p)
	again := alice.registerWorkingOn("a2", "acme/api", "back").Session.ID
	settle(r)
	m = bob.post(api.PostMessageRequest{SessionID: b, Scope: new(repoScope("acme/api")), Kind: api.KindWarning, Body: "once more"})
	if got := deliveriesOf(t, r, m.ID); !slices.Contains(got, api.Delivery{SessionID: again, Urgency: api.UrgencyBoundary}) {
		t.Fatalf("after chat on: %+v", got)
	}
	alice.must(http.StatusNoContent, "PUT", turnPath(before.Session.ID, 1), turnBody(1, te("x", "hello")), nil)
	alice.must(http.StatusBadRequest, "PUT", "/api/v1/me/preferences", api.Preferences{Chat: "maybe"}, nil)
}
