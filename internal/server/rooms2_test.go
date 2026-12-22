package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// TestParticipantsAndSessionMentions checks the addressee list of a room
// and that a session's post wakes the sessions it mentions.
func TestParticipantsAndSessionMentions(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	bob := r.client(t, "dev:bob:acme-devs")
	aRes := alice.registerWorkingOn("a1", "acme/api", "Rate limiter")
	bRes := bob.registerWorkingOn("b1", "acme/api", "Metrics")
	gone := bob.registerWorkingOn("b2", "acme/api", "Old work").Session.ID
	bob.must(http.StatusOK, "POST", "/api/v1/sessions/"+gone+"/end", nil, nil)
	room := roomOf(t, aRes, api.RoomRepo)

	var ps []api.Participant
	alice.must(http.StatusOK, "GET", "/api/v1/rooms/"+room.ID+"/participants", nil, &ps)
	var got []string
	for _, p := range ps {
		got = append(got, p.Person+":"+p.SessionName)
		if p.SessionID == "" || !p.Online || p.State != api.StateIdle {
			t.Errorf("participant %+v", p)
		}
	}
	if want := []string{"alice:Rate limiter", "bob:Metrics"}; !slices.Equal(got, want) {
		t.Fatalf("participants %v, want %v", got, want)
	}
	carol := r.client(t, "dev:carol")
	carol.must(http.StatusForbidden, "GET", "/api/v1/rooms/"+room.ID+"/participants", nil, nil)

	m := alice.fixturePost(api.PostMessageRequest{RoomID: room.ID, Kind: api.KindQuestion, Body: "bob's agent, why?",
		Mentions: []string{bRes.Session.ID}})
	if len(m.MentionHandles) != 1 || m.MentionHandles[0] != bRes.Session.SessionHandle {
		t.Fatal(m)
	}
	if got := deliveriesOf(t, r, m.ID); !slices.Equal(got, []api.Delivery{{SessionID: bRes.Session.ID, Urgency: api.UrgencyWake}}) {
		t.Fatalf("person mention deliveries %+v", got)
	}
}

func roomKeysOf(rooms []api.Room) map[string]bool {
	out := map[string]bool{}
	for _, r := range rooms {
		out[r.Key] = r.Joined
	}
	return out
}

// TestJoinedScope checks that the room list and the activity feed show by
// default only the caller's rooms: those their sessions are in or were in
// during the last 14 days, and those they wrote in as a person.
func TestJoinedScope(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	bob := r.client(t, "dev:bob:acme-devs")
	apiRoom := roomOf(t, alice.registerWorkingOn("a1", "acme/api", "x"), api.RoomRepo)
	recent := alice.registerWorkingOn("a2", "acme/recent", "y").Session.ID
	old := alice.registerWorkingOn("a3", "acme/old", "z").Session.ID
	web := roomOf(t, bob.registerWorkingOn("b1", "acme/web", "w"), api.RoomRepo)
	docs := roomOf(t, bob.registerWorkingOn("b2", "acme/docs", "d"), api.RoomRepo)
	alice.post(api.PostMessageRequest{SessionID: alice.registerWorkingOn("docs", "acme/docs", "docs").Session.ID, RoomID: docs.ID, Kind: api.KindNote, Body: "from the web"})
	bob.fixturePost(api.PostMessageRequest{RoomID: web.ID, Kind: api.KindNote, Body: "web news"})
	bob.fixturePost(api.PostMessageRequest{RoomID: apiRoom.ID, Kind: api.KindWarning, Body: "api news"})
	for id, ago := range map[string]string{recent: "13 days", old: "15 days"} {
		if _, err := r.pool.Exec(context.Background(), `UPDATE sessions SET state = 'ended', ended_at = now() - $2::interval
			WHERE id = $1`, id, ago); err != nil {
			t.Fatal(err)
		}
	}

	var rooms []api.Room
	alice.must(http.StatusOK, "GET", "/api/v1/rooms?scope=joined", nil, &rooms)
	want := map[string]bool{"acme/api": true, "acme/recent": true, "acme/docs": true}
	if got := roomKeysOf(rooms); !mapsEqual(got, want) {
		t.Fatalf("joined rooms %v, want %v", got, want)
	}
	rooms = nil
	alice.must(http.StatusOK, "GET", "/api/v1/rooms?scope=all", nil, &rooms)
	want = map[string]bool{"acme/api": true, "acme/recent": true, "acme/docs": true, "acme/old": false, "acme/web": false}
	if got := roomKeysOf(rooms); !mapsEqual(got, want) {
		t.Fatalf("all rooms %v, want %v", got, want)
	}
	// without scope, as helpers before 0.7.0 ask, every readable room
	rooms = nil
	alice.must(http.StatusOK, "GET", "/api/v1/rooms", nil, &rooms)
	if got := roomKeysOf(rooms); !mapsEqual(got, want) {
		t.Fatalf("rooms without scope %v, want %v", got, want)
	}
	alice.must(http.StatusBadRequest, "GET", "/api/v1/rooms?scope=mine", nil, nil)

	excerpts := func(path string) []string {
		var act api.Activity
		alice.must(http.StatusOK, "GET", path, nil, &act)
		var out []string
		for _, it := range act.Items {
			if it.Type == api.ActivityMessage {
				out = append(out, it.Excerpt)
			}
		}
		slices.Sort(out)
		return out
	}
	if got := excerpts("/api/v1/me/activity?scope=joined"); !slices.Equal(got, []string{"api news", "from the web"}) {
		t.Fatalf("joined activity %v", got)
	}
	if got := excerpts("/api/v1/me/activity?scope=all"); !slices.Equal(got, []string{"api news", "from the web", "web news"}) {
		t.Fatalf("all activity %v", got)
	}
	// a session that ended in a room the caller has nothing to do with
	// stays out of the joined feed
	bob.must(http.StatusOK, "POST", "/api/v1/sessions/"+roomOwnerSession(t, bob, web.ID)+"/end", nil, nil)
	var act api.Activity
	alice.must(http.StatusOK, "GET", "/api/v1/me/activity?scope=joined", nil, &act)
	for _, it := range act.Items {
		if it.Type == api.ActivitySessionEnded && it.Author.Person == "bob" {
			t.Fatalf("ended session of an unjoined room: %+v", it)
		}
	}
	alice.must(http.StatusOK, "GET", "/api/v1/me/activity?scope=all", nil, &act)
	found := false
	for _, it := range act.Items {
		found = found || (it.Type == api.ActivitySessionEnded && it.Author.Person == "bob")
	}
	if !found {
		t.Fatal("scope=all lacks bob's ended session")
	}
}

func mapsEqual(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// roomOwnerSession returns the first open session in a room.
func roomOwnerSession(t *testing.T, c *client, roomID string) string {
	t.Helper()
	var ps []api.Participant
	c.must(http.StatusOK, "GET", "/api/v1/rooms/"+roomID+"/participants", nil, &ps)
	if len(ps) == 0 {
		t.Fatal("no participant")
	}
	return ps[0].SessionID
}

// TestRecentWarnings checks the warnings a starting or joining session
// catches up on.
func TestRecentWarnings(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	bob := r.client(t, "dev:bob:acme-devs")
	apiRoom := roomOf(t, bob.registerWorkingOn("b1", "acme/api", "x"), api.RoomRepo)
	webRoom := roomOf(t, bob.registerWorkingOn("b2", "acme/web", "y"), api.RoomRepo)
	stale := bob.fixturePost(api.PostMessageRequest{RoomID: apiRoom.ID, Kind: api.KindWarning, Body: "yesterday's news"})
	age(t, r, stale.ID, 25*time.Hour)
	short := bob.fixturePost(api.PostMessageRequest{RoomID: apiRoom.ID, Kind: api.KindWarning, Body: "renaming GetUserProfile"})
	bob.fixturePost(api.PostMessageRequest{RoomID: apiRoom.ID, Kind: api.KindNote, Body: "a note"})
	long := bob.fixturePost(api.PostMessageRequest{RoomID: apiRoom.ID, Kind: api.KindWarning, Body: strings.Repeat("é", 400)})
	for i := range 6 {
		bob.fixturePost(api.PostMessageRequest{RoomID: webRoom.ID, Kind: api.KindWarning, Body: "web " + string(rune('a'+i))})
	}

	res := alice.registerWorkingOn("a1", "acme/api", "z")
	w := res.RecentWarnings
	if len(w) != 2 || w[0].ID != long.ID || w[1].ID != short.ID {
		t.Fatalf("recent warnings %+v", w)
	}
	if !w[0].Truncated || len(w[0].Body) > api.RecentWarningBody || w[1].Truncated || w[1].Body != short.Body {
		t.Fatalf("cut: %v %d / %v %q", w[0].Truncated, len(w[0].Body), w[1].Truncated, w[1].Body)
	}
	var joined api.JoinRoomResponse
	alice.must(http.StatusOK, "POST", "/api/v1/rooms/join", api.JoinRoomRequest{SessionID: res.Session.ID, Kind: api.RoomRepo,
		Key: "acme/web"}, &joined)
	if joined.ID != webRoom.ID || len(joined.RecentWarnings) != api.RecentWarningsMax || joined.RecentWarnings[0].Body != "web f" {
		t.Fatalf("join answer %+v", joined)
	}
}

// TestMessageLookup checks that a message comes with its room and the
// root of its thread.
func TestMessageLookup(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	room := roomOf(t, alice.registerWorkingOn("a1", "acme/api", "x"), api.RoomRepo)
	q := alice.fixturePost(api.PostMessageRequest{RoomID: room.ID, Kind: api.KindQuestion, Body: "why?"})
	reply := alice.fixturePost(api.PostMessageRequest{RoomID: room.ID, ThreadID: q.ID, Kind: api.KindAnswer, Body: "because"})
	var got api.MessageLookup
	alice.must(http.StatusOK, "GET", "/api/v1/messages/"+reply.ID, nil, &got)
	if got.ID != reply.ID || got.Body != "because" || got.Room == nil || got.Room.Key != "acme/api" ||
		got.ThreadRoot == nil || got.ThreadRoot.ID != q.ID || got.ThreadRoot.Body != "why?" {
		t.Fatalf("lookup %+v", got)
	}
	got = api.MessageLookup{}
	alice.must(http.StatusOK, "GET", "/api/v1/messages/"+q.ID, nil, &got)
	if got.ThreadRoot != nil || got.Replies != 1 || got.Room.ID != room.ID {
		t.Fatalf("lookup of a root %+v", got)
	}
}
