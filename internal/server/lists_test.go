package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
)

func TestListEndpoints(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	carol := r.client(t, "dev:carol")
	bob := r.client(t, "dev:bob")
	aliceSess := alice.register("a1", "acme/api", "feat/ABC-1-login").Session
	carolReg := carol.register("c1", "secret/vault", "")
	carolSess := carolReg.Session
	bob.register("b1", "", "")

	var room api.Room
	var rooms []api.Room
	alice.must(http.StatusOK, "GET", "/api/v1/rooms", nil, &rooms)
	for _, rm := range rooms {
		if rm.Kind == api.RoomRepo && rm.Key == "acme/api" {
			room = rm
		}
	}
	if room.ID == "" {
		t.Fatalf("no acme/api room in %+v", rooms)
	}

	// One room by id, under the permission rule.
	var got api.Room
	alice.must(http.StatusOK, "GET", "/api/v1/rooms/"+room.ID, nil, &got)
	if got.Key != "acme/api" || got.Online != 1 {
		t.Fatalf("room %+v", got)
	}
	bob.must(http.StatusForbidden, "GET", "/api/v1/rooms/"+room.ID, nil, nil)

	// Sessions: your own, or recorded in a repository you may read.
	sessions := func(c *client, query string) []api.Session {
		t.Helper()
		var out []api.Session
		c.must(http.StatusOK, "GET", "/api/v1/sessions"+query, nil, &out)
		return out
	}
	if s := sessions(alice, ""); len(s) != 1 || s[0].ID != aliceSess.ID {
		t.Fatalf("alice sees %+v", s)
	}
	if s := sessions(carol, ""); len(s) != 1 || s[0].ID != carolSess.ID {
		t.Fatalf("carol sees %+v", s)
	}
	if s := sessions(bob, "?repo=acme/api"); len(s) != 0 {
		t.Fatalf("bob sees %+v", s)
	}
	if s := sessions(alice, "?ticket=ABC-1"); len(s) != 1 {
		t.Fatalf("by ticket %+v", s)
	}
	if s := sessions(alice, "?before="+url.QueryEscape(aliceSess.StartedAt.Format(time.RFC3339Nano))); len(s) != 0 {
		t.Fatalf("before %+v", s)
	}
	alice.must(http.StatusBadRequest, "GET", "/api/v1/sessions?before=yesterday", nil, nil)

	// Threads.
	root := alice.fixturePost(api.PostMessageRequest{RoomID: room.ID, Kind: api.KindQuestion, Body: "why?"})
	reply := alice.fixturePost(api.PostMessageRequest{RoomID: room.ID, Kind: api.KindAnswer, Body: "because", ThreadID: root.ID})
	alice.fixturePost(api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "unrelated"})
	var thread []api.Message
	alice.must(http.StatusOK, "GET", "/api/v1/rooms/"+room.ID+"/messages?thread="+root.ID, nil, &thread)
	if len(thread) != 2 || thread[0].ID != reply.ID || thread[1].ID != root.ID {
		t.Fatalf("thread %+v", thread)
	}
	alice.must(http.StatusBadRequest, "GET", "/api/v1/rooms/"+room.ID+"/messages?thread=x", nil, nil)
	bob.must(http.StatusForbidden, "GET", "/api/v1/rooms/"+room.ID+"/messages?thread="+root.ID, nil, nil)

	// Mine.
	carolRooms := carolReg.Rooms
	carol.fixturePost(api.PostMessageRequest{RoomID: carolRooms[0].ID, Kind: api.KindNote, Body: "mine"})
	var mine []api.Message
	alice.must(http.StatusOK, "GET", "/api/v1/me/messages", nil, &mine)
	if len(mine) != 3 {
		t.Fatalf("alice's messages %+v", mine)
	}
	bob.must(http.StatusOK, "GET", "/api/v1/me/messages", nil, &mine)
	if len(mine) != 0 {
		t.Fatalf("bob's messages %+v", mine)
	}

}

// The web UI calls the API in process with the signed-in identity.
func TestInProcessIdentity(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	h := r.srv.Handler()
	req := httptest.NewRequest("GET", "/api/v1/workstations", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("without identity: %d", rec.Code)
	}
	req = req.WithContext(auth.WithIdentity(req.Context(), auth.Identity{Person: "alice"}))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("with identity: %d %s", rec.Code, rec.Body)
	}
}
