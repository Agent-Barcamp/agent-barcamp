package server

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// TestReadByMessageID checks that a person's read marker also moves to a
// message named by id, which must be one of the room's.
func TestReadByMessageID(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	bob := r.client(t, "dev:bob:acme-devs")
	room := roomOf(t, alice.registerWorkingOn("a1", "acme/api", "x"), api.RoomRepo)
	web := roomOf(t, alice.registerWorkingOn("a2", "acme/web", "y"), api.RoomRepo)
	bob.registerWorkingOn("b1", "acme/api", "w")
	bob.fixturePost(api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "one"})
	newest := bob.fixturePost(api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "two"})
	other := bob.fixturePost(api.PostMessageRequest{RoomID: web.ID, Kind: api.KindNote, Body: "elsewhere"})

	alice.must(http.StatusNotFound, "POST", "/api/v1/rooms/"+room.ID+"/read", api.ReadRequest{MessageID: other.ID}, nil)
	alice.must(http.StatusNoContent, "POST", "/api/v1/rooms/"+room.ID+"/read", api.ReadRequest{MessageID: newest.ID}, nil)
	if n := unreadIn(t, alice, room.ID); n != 0 {
		t.Fatalf("unread after reading %d", n)
	}
}

// TestHistoryReadAdvancesUnread checks that a session reading a room's
// newest messages with mark_read moves its person's read marker,
// acknowledges its wake deliveries of them, so that they are not delivered
// again, and tells the person's workstations which messages it read.
func TestHistoryReadAdvancesUnread(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	ctx := context.Background()
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	bob := r.client(t, "dev:bob:acme-devs").enrol("desk")
	room := roomOf(t, alice.registerWorkingOn("a1", "acme/api", "x"), api.RoomRepo)
	b := bob.registerWorkingOn("b1", "acme/api", "w").Session
	st, code, _ := bob.stream("")
	if code != http.StatusOK {
		t.Fatalf("stream %d", code)
	}
	defer st.close()
	q := alice.fixturePost(api.PostMessageRequest{RoomID: room.ID, Kind: api.KindQuestion, Body: "who owns the api?", Mentions: []string{b.ID}})
	alice.fixturePost(api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "context"})
	if n := unreadIn(t, bob, room.ID); n != 2 {
		t.Fatalf("unread before %d", n)
	}
	messages := "/api/v1/rooms/" + room.ID + "/messages"

	// an older page and someone else's session change nothing
	bob.must(http.StatusOK, "GET", messages+"?before="+strconv.FormatInt(q.Seq+1, 10)+"&mark_read="+b.ID, nil, nil)
	alice.must(http.StatusForbidden, "GET", messages+"?mark_read="+b.ID, nil, nil)
	if n := unreadIn(t, bob, room.ID); n != 2 {
		t.Fatalf("unread after an older page %d", n)
	}

	bob.must(http.StatusOK, "GET", messages+"?mark_read="+b.ID, nil, nil)
	if n := unreadIn(t, bob, room.ID); n != 0 {
		t.Fatalf("unread after reading %d", n)
	}
	sess, err := r.srv.Store.GetSession(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	last, err := r.srv.Store.MaxEventSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := r.srv.Store.UnackedWakes(ctx, sess.WorkstationID, last); err != nil || len(again) != 0 {
		t.Fatalf("delivered again: %+v %v", again, err)
	}
	ev := st.next(api.EventMessagesRead).Event
	if ev.SessionID != b.ID || ev.RoomID != room.ID || !slices.Equal(ev.MessageIDs, []string{q.ID}) {
		t.Fatalf("event %+v", ev)
	}
}

// unreadIn returns the caller's unread count of a room.
func unreadIn(t *testing.T, c *client, roomID string) int {
	t.Helper()
	var rooms []api.Room
	c.must(http.StatusOK, "GET", "/api/v1/rooms", nil, &rooms)
	for _, rm := range rooms {
		if rm.ID == roomID {
			return rm.Unread
		}
	}
	t.Fatalf("room %s not listed", roomID)
	return 0
}
