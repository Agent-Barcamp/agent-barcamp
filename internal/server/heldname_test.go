package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/scan"
)

// TestHeldTurnHidesSessionName checks that a session's name never carries
// text derived from its transcript while one of its turns is held for
// review: presence, messages, the session and the inbox name it by its
// branch, until the turn is released and the helper reports the
// attributes again.
func TestHeldTurnHidesSessionName(t *testing.T) {
	scanner, err := scan.NewCommand(writeFakeScanner(t), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	r := newClusterWith(t, 1, nil, func(d *Deps) { d.Scanner = scanner })[0]
	ctx := context.Background()
	alice := r.client(t, "dev:alice:acme-devs")
	bob := r.client(t, "dev:bob:acme-devs")
	leaky := "use the key FAKE-SECRET for the bucket"
	attrs := []api.Attribute{{Name: "branch", Value: "feat/limiter"}, {Name: "working_on", Value: leaky, Transcript: true}}
	var res api.RegisterSessionResponse
	alice.must(http.StatusOK, "POST", "/api/v1/sessions", api.RegisterSessionRequest{
		Harness: api.HarnessClaudeCode, HarnessSessionID: "a1", Repo: "acme/api", Attributes: attrs,
		AutoJoin: []api.RoomRef{{Kind: api.RoomRepo, Key: "acme/api"}},
	}, &res)
	a, room := res.Session.ID, roomOf(t, res, api.RoomRepo)
	bob.registerWorkingOn("b1", "acme/api", "Metrics")
	msg := alice.post(api.PostMessageRequest{SessionID: a, RoomID: room.ID, Kind: api.KindNote, Body: "hi"})

	alice.must(http.StatusNoContent, "PUT", turnPath(a, 1), turnBody(1, te("x", leaky)), nil)
	if more, err := r.srv.scanOnce(ctx); err != nil || !more {
		t.Fatalf("scan: %v %v", more, err)
	}

	names := func(c *client) map[string]string {
		t.Helper()
		out := map[string]string{}
		var ps []api.Presence
		c.must(http.StatusOK, "GET", "/api/v1/rooms/"+room.ID+"/presence", nil, &ps)
		for _, p := range ps {
			if p.Session.ID == a {
				out["presence"] = p.Session.SessionName
				for _, at := range p.Session.Attributes {
					if at.Name == "working_on" {
						out["presence attribute"] = at.Value
					}
				}
			}
		}
		var s api.Session
		c.must(http.StatusOK, "GET", "/api/v1/sessions/"+a, nil, &s)
		out["session"] = s.SessionName
		var m api.Message
		c.must(http.StatusOK, "GET", "/api/v1/messages/"+msg.ID, nil, &m)
		out["message"] = m.Author.SessionName
		return out
	}
	for who, c := range map[string]*client{"bob": bob, "alice": alice} {
		for where, name := range names(c) {
			if name != "feat/limiter" {
				t.Errorf("%s sees %s %q while a turn is held", who, where, name)
			}
		}
	}
	var in api.Inbox
	alice.must(http.StatusOK, "GET", "/api/v1/me/inbox", nil, &in)
	if len(in.Items) != 1 || in.Items[0].Author.SessionName != "feat/limiter" {
		t.Fatalf("held turn item %+v", in.Items)
	}
	// a heartbeat with the same attributes keeps the name hidden
	alice.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+a, api.UpdateSessionRequest{Attributes: &attrs}, nil)
	if got := names(bob)["presence"]; got != "feat/limiter" {
		t.Fatalf("after a heartbeat bob sees %q", got)
	}

	// once released, the next report names the session again
	alice.must(http.StatusNoContent, "POST", turnPath(a, 1)+"/release", nil, nil)
	alice.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+a, api.UpdateSessionRequest{Attributes: &attrs}, nil)
	if got := names(bob)["presence"]; got != leaky {
		t.Fatalf("after release bob sees %q", got)
	}
}
