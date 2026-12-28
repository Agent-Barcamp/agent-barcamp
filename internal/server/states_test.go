package server

import (
	"context"
	"net/http"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

func ptr[T any](v T) *T { return &v }

// silence makes a session last heard from an age ago.
func silence(t *testing.T, r *replica, sessionID, age string) {
	t.Helper()
	if _, err := r.pool.Exec(context.Background(),
		`UPDATE sessions SET last_seen_at = now() - $2::interval WHERE id = $1`, sessionID, age); err != nil {
		t.Fatal(err)
	}
}

func TestAwaySessions(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	quiet := alice.register("a1", "acme/api", "").Session
	busy := alice.register("a2", "acme/api", "").Session
	stopped := alice.register("a3", "acme/api", "").Session
	alice.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+busy.ID, api.UpdateSessionRequest{State: ptr(api.StateBusy)}, nil)
	alice.must(http.StatusOK, "POST", "/api/v1/sessions/"+stopped.ID+"/end", nil, nil)
	// just inside the online window
	silence(t, r, busy.ID, "170 seconds")
	silence(t, r, quiet.ID, "4 minutes")
	silence(t, r, stopped.ID, "4 minutes")

	get := func(id string) api.Session {
		t.Helper()
		var s api.Session
		alice.must(http.StatusOK, "GET", "/api/v1/sessions/"+id, nil, &s)
		return s
	}
	if s := get(quiet.ID); s.State != api.StateAway || s.AwaySince == nil {
		t.Fatalf("silent session %+v", s)
	}
	if s := get(busy.ID); s.State != api.StateBusy || s.AwaySince != nil {
		t.Fatalf("recently heard from %+v", s)
	}
	if s := get(stopped.ID); s.State != api.StateEnded || s.AwaySince != nil {
		t.Fatalf("stopped session %+v", s)
	}

	list := func(query string) map[string]api.SessionState {
		t.Helper()
		var out []api.Session
		alice.must(http.StatusOK, "GET", "/api/v1/sessions"+query, nil, &out)
		states := map[string]api.SessionState{}
		for _, s := range out {
			states[s.ID] = s.State
		}
		return states
	}
	for query, want := range map[string][]string{
		"":                                  {quiet.ID, busy.ID, stopped.ID},
		"?state=away":                       {quiet.ID},
		"?state=idle":                       {},
		"?state=busy":                       {busy.ID},
		"?state=ended":                      {stopped.ID},
		"?state=busy&state=idle&state=away": {quiet.ID, busy.ID},
	} {
		got := list(query)
		if len(got) != len(want) {
			t.Errorf("%q: %v, want %v", query, got, want)
		}
		for _, id := range want {
			if _, ok := got[id]; !ok {
				t.Errorf("%q misses %s", query, id)
			}
		}
	}
	alice.must(http.StatusBadRequest, "GET", "/api/v1/sessions?state=stopped", nil, nil)
	alice.must(http.StatusBadRequest, "GET", "/api/v1/sessions/count?state=away&state=gone", nil, nil)

	var rooms []api.Room
	alice.must(http.StatusOK, "GET", "/api/v1/rooms", nil, &rooms)
	var participants []api.Participant
	alice.must(http.StatusOK, "GET", "/api/v1/rooms/"+rooms[0].ID+"/participants", nil, &participants)
	for _, p := range participants {
		if p.SessionID == quiet.ID && (p.State != api.StateAway || p.Online) {
			t.Errorf("participant %+v", p)
		}
	}

	// search names the writing session's state
	alice.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+quiet.ID, api.UpdateSessionRequest{}, nil)
	alice.post(api.PostMessageRequest{SessionID: quiet.ID, RoomID: rooms[0].ID, Kind: api.KindNote, Body: "kumquat"})
	silence(t, r, quiet.ID, "4 minutes")
	var hits []api.SearchHit
	alice.must(http.StatusOK, "GET", "/api/v1/search?q=kumquat", nil, &hits)
	if len(hits) != 1 || hits[0].SessionState != api.StateAway {
		t.Errorf("search %+v", hits)
	}

	// away is the server's judgement: no helper sets it
	alice.must(http.StatusBadRequest, "PATCH", "/api/v1/sessions/"+quiet.ID, api.UpdateSessionRequest{State: ptr(api.StateAway)}, nil)
	var back api.Session
	alice.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+quiet.ID, api.UpdateSessionRequest{}, &back)
	if back.State != api.StateIdle || back.AwaySince != nil || get(quiet.ID).State != api.StateIdle {
		t.Fatalf("after a heartbeat %+v", back)
	}
}

func TestSessionCount(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	carol := r.client(t, "dev:carol")
	bob := r.client(t, "dev:bob")
	stop := func(c *client, harnessID, repo string, also ...string) {
		t.Helper()
		id := c.register(harnessID, repo, "").Session.ID
		for _, other := range also {
			c.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+id, api.UpdateSessionRequest{Repo: &other}, nil)
		}
		c.must(http.StatusOK, "POST", "/api/v1/sessions/"+id+"/end", nil, nil)
	}
	stop(alice, "a1", "acme/api")
	stop(alice, "a2", "")
	alice.register("a3", "acme/api", "feat/x")
	// carol reads only secret/**; alice reads only acme/**
	stop(carol, "c1", "secret/vault")
	stop(carol, "c2", "secret/vault")
	stop(carol, "c3", "acme/web")
	stop(carol, "c4", "")
	stop(carol, "c5", "secret/vault", "acme/api")

	count := func(c *client, query string) int {
		t.Helper()
		var out api.SessionCount
		c.must(http.StatusOK, "GET", "/api/v1/sessions/count"+query, nil, &out)
		return out.Count
	}
	for _, tc := range []struct {
		who   *client
		query string
		want  int
	}{
		{alice, "?state=ended", 4}, // her two, acme/web and the one that also worked in acme/api
		{alice, "", 5},
		{carol, "?state=ended", 5},
		{bob, "?state=ended", 0},
		{alice, "?state=ended&repo=secret/vault", 1}, // readable through acme/api
		{alice, "?state=ended&person=carol", 2},
		{alice, "?state=ended&attribute=branch=feat/x", 0},
		{alice, "?state=idle", 1},
		{alice, "?state=ended&limit=1", 4},
	} {
		if got := count(tc.who, tc.query); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.query, got, tc.want)
		}
		var listed []api.Session
		if tc.query != "?state=ended&limit=1" {
			tc.who.must(http.StatusOK, "GET", "/api/v1/sessions"+tc.query, nil, &listed)
			if len(listed) != tc.want {
				t.Errorf("%s: the list has %d, the count says %d", tc.query, len(listed), tc.want)
			}
		}
	}
}
