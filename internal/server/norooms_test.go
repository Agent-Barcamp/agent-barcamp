package server

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// bare registers a session without naming any room, as helpers from 0.18.0
// do.
func (c *client) bare(harnessID, repo string) api.Session {
	c.t.Helper()
	var res api.RegisterSessionResponse
	c.must(http.StatusOK, "POST", "/api/v1/sessions", api.RegisterSessionRequest{
		Harness: api.HarnessClaudeCode, HarnessSessionID: harnessID, Repo: repo, Attributes: []api.Attribute{}}, &res)
	return res.Session
}

// TestRoomRoutesSayToUpdate checks what a client before 0.18.0 is told.
func TestRoomRoutesSayToUpdate(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	sess := alice.bare("a1", "acme/api")
	const id = "00000000-0000-0000-0000-000000000000"
	for _, c := range []string{"GET /api/v1/rooms", "POST /api/v1/rooms/join", "GET /api/v1/rooms/" + id,
		"POST /api/v1/rooms/" + id + "/leave", "GET /api/v1/rooms/" + id + "/messages", "GET /api/v1/rooms/" + id + "/presence",
		"GET /api/v1/rooms/" + id + "/participants", "POST /api/v1/rooms/" + id + "/read"} {
		method, path, _ := strings.Cut(c, " ")
		var e api.Error
		if got := alice.do(method, path, nil, &e); got != http.StatusNotFound || !strings.Contains(e.Message, "0.18.0 or later") {
			t.Errorf("%s: %d %+v", c, got, e)
		}
	}
	for what, c := range map[string]struct{ method, path string }{
		"post by room":   {"POST", "/api/v1/messages"},
		"search by room": {"GET", "/api/v1/search?q=x&room=" + id},
	} {
		var body any
		if c.method == "POST" {
			body = map[string]any{"session_id": sess.ID, "room_id": id, "kind": "note", "body": "x"}
		}
		var e api.Error
		if got := alice.do(c.method, c.path, body, &e); got != http.StatusBadRequest || !strings.Contains(e.Message, "0.18.0 or later") {
			t.Errorf("%s: %d %+v", what, got, e)
		}
	}
}

// TestRegistrationNamesNoRooms checks that a helper that still proposes
// rooms joins none and gets none back.
func TestRegistrationNamesNoRooms(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	var res map[string]json.RawMessage
	alice.must(http.StatusOK, "POST", "/api/v1/sessions", map[string]any{
		"harness": "claude-code", "harness_session_id": "a1", "repo": "acme/api", "attributes": []any{},
		"auto_join": []map[string]string{{"kind": "repo", "key": "acme/api"}, {"kind": "repo", "key": "secret/vault"}}}, &res)
	for _, field := range []string{"rooms", "refused", "recent_warnings"} {
		if v, ok := res[field]; ok {
			t.Errorf("registration answers %s: %s", field, v)
		}
	}
	var members int
	if err := r.pool.QueryRow(context.Background(), `SELECT count(*) FROM memberships`).Scan(&members); err != nil || members != 0 {
		t.Fatalf("%d memberships %v", members, err)
	}
}

// TestRetractionReachesDelivered checks that a session a message was
// delivered to hears of its deletion, long after the delivery was pruned and
// without being in any room.
func TestRetractionReachesDelivered(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	bob := r.client(t, "dev:bob:acme-devs").enrol("desk")
	a := alice.bare("a1", "acme/api")
	b := bob.bare("b1", "acme/api")
	sc := api.Scope{Kind: api.ScopeRepo, Repo: "acme/api"}
	m := alice.post(api.PostMessageRequest{SessionID: a.ID, Scope: &sc, Kind: api.KindNote, Body: "the deploy token moved",
		Mentions: []string{b.ID}})
	sql(t, r, `UPDATE deliveries SET created_at = now() - interval '25 hours'`)
	maintain(t, r)

	st, _, _ := bob.stream("")
	alice.must(http.StatusNoContent, "DELETE", "/api/v1/messages/"+m.ID, nil, nil)
	if ev := st.next(api.EventMessageRetracted).Event; ev.MessageID != m.ID {
		t.Fatalf("retraction %+v", ev)
	}
	var sessions []string
	if err := r.pool.QueryRow(context.Background(), `SELECT sessions::text[] FROM retractions WHERE message_id = $1`, m.ID).
		Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	want(t, "sessions to redact", sessions, b.ID)
}

// TestPresenceStaysOnItsWorkstation checks that no workstation hears of the
// sessions of another, also not of one it has a direct conversation with.
func TestPresenceStaysOnItsWorkstation(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	bob := r.client(t, "dev:bob:acme-devs").enrol("desk")
	a, b := alice.bare("a1", "acme/api"), bob.bare("b1", "acme/api")
	alice.post(api.PostMessageRequest{SessionID: a.ID, ToSessionID: b.ID, Kind: api.KindNote, Body: "hi"})
	st, _, _ := bob.stream("")
	alice.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+a.ID, api.UpdateSessionRequest{State: ptr(api.StateBusy)}, nil)
	bob.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+b.ID, api.UpdateSessionRequest{State: ptr(api.StateBusy)}, nil)
	if ev := st.next(api.EventPresenceChanged).Event; ev.SessionID != b.ID {
		t.Fatalf("presence of %s, want the own session", ev.SessionID)
	}
}

// TestOldGeneralMessages checks that the operators alone still read what the
// general room holds.
func TestOldGeneralMessages(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	op := r.client(t, "dev:olga:ops")
	id := generalRoomNote(t, r)
	op.must(http.StatusOK, "GET", "/api/v1/messages/"+id, nil, nil)
	r.client(t, "dev:bob:acme-devs").must(http.StatusNotFound, "GET", "/api/v1/messages/"+id, nil, nil)
}

// TestSessionConfigDropsRooms checks that a session configuration file that
// still sets rooms loads, and that helpers are told of none.
func TestSessionConfigDropsRooms(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.json")
	if err := os.WriteFile(path, []byte(`{"rooms":{"general":false,"rules":[{"kind":"general","attribute":"x"}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{SessionConfig: path}
	got, err := cfg.LoadSessionConfig()
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := json.Marshal(got); strings.Contains(string(data), "rooms") {
		t.Fatalf("published %s", data)
	}
}

// TestSilentEndIsAnnouncedToItsWorkstation checks that a silently stopped
// session is announced where another session of the workstation runs.
func TestSilentEndIsAnnouncedToItsWorkstation(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	laptop := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	quiet := laptop.bare("a1", "acme/api")
	laptop.bare("a2", "acme/api")
	alone := r.client(t, "dev:bob:acme-devs").enrol("desk").bare("b1", "acme/api")
	before := [2]int{len(presences(t, r, quiet.ID)), len(presences(t, r, alone.ID))}
	silence(t, r, quiet.ID, (25 * time.Hour).String())
	silence(t, r, alone.ID, (25 * time.Hour).String())
	maintain(t, r)
	want(t, "beside a running session", presences(t, r, quiet.ID)[before[0]:], "ended")
	want(t, "alone on its workstation", presences(t, r, alone.ID)[before[1]:])
}

// A replica of 0.18.0 still writes memberships of other rooms while the
// rollout runs, after migration 0018 removed them. They bring no events.
func TestLateMembershipsBringNoEvents(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	msg := alice.say(api.KindNote, "not for bob", repoScope("acme/api"))
	sql(t, r, `INSERT INTO memberships (room_id, session_id) SELECT room_id, $2 FROM messages WHERE id = $1`, msg.ID, bob.id)
	var workstation string
	if err := r.pool.QueryRow(context.Background(), `SELECT workstation_id FROM sessions WHERE id = $1`, bob.id).Scan(&workstation); err != nil {
		t.Fatal(err)
	}
	events, err := r.srv.Store.EventsFor(context.Background(), workstation, 0, math.MaxInt64, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Message != nil && e.Message.ID == msg.ID {
			t.Fatalf("bob receives %+v", e)
		}
	}
}
