package server

import (
	"net/http"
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
	room := roomOf(t, before, api.RoomRepo)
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

	// chat off: open sessions leave their rooms, new ones join none
	alice.must(http.StatusOK, "PUT", "/api/v1/me/preferences", api.Preferences{Chat: api.PreferenceOff}, &p)
	if p != (api.Preferences{Memory: api.PreferenceOff, Chat: api.PreferenceOff}) {
		t.Fatalf("after chat off %+v", p)
	}
	res := alice.registerWorkingOn("a1", "acme/api", "quiet")
	if len(res.Rooms) != 0 || len(res.Refused) != 1 || res.Refused[0].Code != "chat_off" ||
		res.Preferences == nil || res.Preferences.Chat != api.PreferenceOff {
		t.Fatalf("registration with chat off %+v", res)
	}
	var ps []api.Presence
	bob.must(http.StatusOK, "GET", "/api/v1/rooms/"+room.ID+"/presence", nil, &ps)
	if len(ps) != 0 {
		t.Fatalf("presence of a chat-off person %+v", ps)
	}
	if code := alice.do("POST", "/api/v1/rooms/join", api.JoinRoomRequest{SessionID: res.Session.ID, Kind: api.RoomRepo,
		Key: "acme/api"}, &e); code != http.StatusConflict || e.Code != "chat_off" {
		t.Fatalf("join with chat off: %d %+v", code, e)
	}
	b := bob.registerWorkingOn("b1", "acme/api", "x").Session.ID
	if code := bob.do("POST", "/api/v1/messages", api.PostMessageRequest{SessionID: b, ToSessionID: res.Session.ID,
		Kind: api.KindQuestion, Body: "there?"}, &e); code != http.StatusConflict || e.Code != "chat_off" {
		t.Fatalf("message to a chat-off session: %d %+v", code, e)
	}
	m := bob.post(api.PostMessageRequest{SessionID: b, RoomID: room.ID, Kind: api.KindWarning, Body: "fyi",
		Mentions: []string{res.Session.ID, before.Session.ID}})
	if got := deliveriesOf(t, r, m.ID); len(got) != 0 {
		t.Fatalf("deliveries to a chat-off person %+v", got)
	}

	// back on: the next registration joins again
	alice.must(http.StatusOK, "PUT", "/api/v1/me/preferences", api.Preferences{Memory: api.PreferenceOn, Chat: api.PreferenceOn}, &p)
	if res := alice.registerWorkingOn("a2", "acme/api", "back"); len(res.Rooms) != 1 {
		t.Fatalf("registration after chat on %+v", res)
	}
	alice.must(http.StatusNoContent, "PUT", turnPath(before.Session.ID, 1), turnBody(1, te("x", "hello")), nil)
	alice.must(http.StatusBadRequest, "PUT", "/api/v1/me/preferences", api.Preferences{Chat: "maybe"}, nil)
}
