package server

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// read is what a caller gets for a message, its thread and about.
func (c *client) thread(id, query string) api.MessagePage {
	c.t.Helper()
	var page api.MessagePage
	c.must(http.StatusOK, "GET", "/api/v1/messages/"+id+"/thread?"+query, nil, &page)
	return page
}

func (c *client) presence(query string) []string {
	c.t.Helper()
	var out []api.Presence
	c.must(http.StatusOK, "GET", "/api/v1/presence?"+query, nil, &out)
	ids := []string{}
	for _, p := range out {
		ids = append(ids, p.Session.ID)
	}
	slices.Sort(ids)
	return ids
}

func ids(msgs []api.Message) []string {
	out := []string{}
	for _, m := range msgs {
		out = append(out, m.ID)
	}
	return out
}

// TestMessagesSayWhatTheyAreAbout checks that every answer with a message
// names its scope, or that of the message that started its thread, and
// whether it is direct.
func TestMessagesSayWhatTheyAreAbout(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice, bob := join(t, r, "dev:alice:acme-devs", "acme/api"), join(t, r, "dev:bob:acme-devs", "acme/api")
	events, _, _ := bob.stream("")
	about := pathScope("acme/api", "cmd")
	q := alice.say(api.KindQuestion, "zebra question", about, bob.id)
	reply := bob.post(api.PostMessageRequest{SessionID: bob.id, RoomID: bob.room.ID, ThreadID: q.ID, Kind: api.KindAnswer, Body: "zebra answer"})
	dm := alice.post(api.PostMessageRequest{SessionID: alice.id, ToSessionID: bob.id, Kind: api.KindQuestion, Body: "zebra direct"})

	check := func(where, id string, scope *api.Scope, direct bool) {
		t.Helper()
		want := &about
		if direct {
			want = nil
		}
		if direct != (id == dm.ID) || (scope == nil) != (want == nil) || scope != nil && *scope != *want {
			t.Errorf("%s: message %s about %+v", where, id, scope)
		}
	}
	all := func(where string, msgs []api.Message) {
		t.Helper()
		if len(msgs) == 0 {
			t.Errorf("%s: no messages", where)
		}
		for _, m := range msgs {
			check(where, m.ID, m.About, m.Direct)
		}
	}
	all("posted", []api.Message{q.Message, reply, dm})
	for range 3 {
		all("event", []api.Message{*events.next(api.EventMessageCreated).Event.Message})
	}
	var got api.MessageLookup
	bob.must(http.StatusOK, "GET", "/api/v1/messages/"+reply.ID, nil, &got)
	all("lookup", []api.Message{got.Message, *got.ThreadRoot})
	all("thread", bob.thread(q.ID, "").Messages)
	var room []api.Message
	bob.must(http.StatusOK, "GET", "/api/v1/rooms/"+bob.room.ID+"/messages", nil, &room)
	all("room", room)
	var mine []api.Message
	bob.must(http.StatusOK, "GET", "/api/v1/me/messages", nil, &mine)
	all("my messages", mine)

	var in api.Inbox
	alice.must(http.StatusOK, "POST", "/api/v1/messages", api.PostMessageRequest{SessionID: alice.id, RoomID: alice.room.ID,
		ThreadID: reply.ID, Kind: api.KindQuestion, Body: "zebra follow-up", Mentions: []string{bob.id}}, nil)
	bob.must(http.StatusOK, "GET", "/api/v1/me/inbox", nil, &in)
	for _, it := range in.Items {
		check("inbox", it.ID, it.About, it.Direct)
	}
	var feed api.Activity
	bob.must(http.StatusOK, "GET", "/api/v1/me/activity?type=message", nil, &feed)
	for _, it := range feed.Items {
		check("activity", it.ID, it.About, it.Direct)
	}
	var hits []api.SearchHit
	bob.must(http.StatusOK, "GET", "/api/v1/search?q=zebra", nil, &hits)
	for _, h := range hits {
		check("search", h.ID, h.About, h.Direct)
	}
	var ex api.Exchanges
	bob.must(http.StatusOK, "GET", "/api/v1/sessions/"+bob.id+"/exchanges", nil, &ex)
	for _, x := range ex.Items {
		check("exchanges", x.ID, x.About, x.Direct)
	}
	var lookup api.ScopeLookup
	bob.must(http.StatusOK, "GET", "/api/v1/responsibilities?history=1&kind=path&repo=acme/api&key=cmd", nil, &lookup)
	for _, n := range lookup.History.Messages {
		check("history", n.ID, n.About, n.Direct)
	}
	if len(in.Items) == 0 || len(feed.Items) != 4 || len(hits) != 4 || len(ex.Items) == 0 || len(lookup.History.Messages) == 0 {
		t.Fatalf("inbox %d, activity %d, search %d, exchanges %d, history %d", len(in.Items), len(feed.Items), len(hits),
			len(ex.Items), len(lookup.History.Messages))
	}
}

func TestThread(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice, bob := join(t, r, "dev:alice:acme-devs", "acme/api"), join(t, r, "dev:bob:acme-devs", "acme/api")
	carol := r.client(t, "dev:carol")
	q := alice.post(api.PostMessageRequest{SessionID: alice.id, RoomID: alice.room.ID, Kind: api.KindQuestion, Body: "why?"})
	one := bob.post(api.PostMessageRequest{SessionID: bob.id, RoomID: bob.room.ID, ThreadID: q.ID, Kind: api.KindAnswer, Body: "one"})
	two := alice.post(api.PostMessageRequest{SessionID: alice.id, RoomID: alice.room.ID, ThreadID: q.ID, Kind: api.KindNote,
		Body: "two", Mentions: []string{bob.id}})
	alice.post(api.PostMessageRequest{SessionID: alice.id, RoomID: alice.room.ID, Kind: api.KindNote, Body: "elsewhere"})

	want(t, "thread of a reply", ids(bob.thread(one.ID, "").Messages), two.ID, one.ID, q.ID)
	page := bob.thread(q.ID, "limit=2")
	want(t, "newest of the thread", ids(page.Messages), two.ID, one.ID)
	want(t, "older", ids(bob.thread(q.ID, "before="+strconv.FormatInt(page.Messages[1].Seq, 10)).Messages), q.ID)
	want(t, "newer", ids(bob.thread(q.ID, "after="+strconv.FormatInt(one.Seq, 10)).Messages), two.ID)
	carol.must(http.StatusNotFound, "GET", "/api/v1/messages/"+q.ID+"/thread", nil, nil)
	bob.must(http.StatusNotFound, "GET", "/api/v1/messages/nope/thread", nil, nil)

	// only one's own session is marked, and no read marker moves
	bob.must(http.StatusForbidden, "GET", "/api/v1/messages/"+q.ID+"/thread?mark_read="+alice.id, nil, nil)
	acked := func(msg string) bool {
		var ok bool
		if err := r.pool.QueryRow(context.Background(), `SELECT acked_at IS NOT NULL FROM deliveries
			WHERE message_id = $1 AND session_id = $2`, msg, bob.id).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if acked(two.ID) {
		t.Fatal("acknowledged before reading")
	}
	events, _, _ := bob.stream("")
	bob.thread(q.ID, "mark_read="+bob.id)
	if !acked(two.ID) {
		t.Fatal("not acknowledged")
	}
	if ev := events.next(api.EventMessagesRead).Event; ev.SessionID != bob.id || !slices.Equal(ev.MessageIDs, []string{two.ID}) {
		t.Fatalf("read event %+v", ev)
	}
	var markers int
	if err := r.pool.QueryRow(context.Background(), `SELECT count(*) FROM read_markers`).Scan(&markers); err != nil || markers != 0 {
		t.Fatalf("read markers %d %v", markers, err)
	}
}

// TestDeletedMessagesLeaveThreadsAndOwnMessages checks that a deleted
// message that reached a session, whose row waits for its retraction, shows
// in no list.
func TestDeletedMessagesLeaveThreadsAndOwnMessages(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice, bob := join(t, r, "dev:alice:acme-devs", "acme/api"), join(t, r, "dev:bob:acme-devs", "acme/api")
	q := alice.post(api.PostMessageRequest{SessionID: alice.id, RoomID: alice.room.ID, Kind: api.KindQuestion, Body: "why?"})
	reply := bob.post(api.PostMessageRequest{SessionID: bob.id, RoomID: bob.room.ID, ThreadID: q.ID, Kind: api.KindAnswer, Body: "oops"})
	bob.must(http.StatusNoContent, "DELETE", "/api/v1/messages/"+reply.ID, nil, nil)

	var msgs []api.Message
	alice.must(http.StatusOK, "GET", "/api/v1/rooms/"+alice.room.ID+"/messages?thread="+q.ID, nil, &msgs)
	want(t, "room thread", ids(msgs), q.ID)
	bob.must(http.StatusOK, "GET", "/api/v1/me/messages", nil, fresh(&msgs))
	want(t, "own messages", ids(msgs))
	want(t, "thread", ids(alice.thread(q.ID, "").Messages), q.ID)
}

func TestScopePresence(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice, bob := join(t, r, "dev:alice:acme-devs", "acme/api"), join(t, r, "dev:bob:acme-devs", "acme/api")
	// erin works elsewhere and holds a path of acme/api
	erin := join(t, r, "dev:erin:acme-devs", "secret/vault")
	erin.declare(api.WorkingOn, pathScope("acme/api", "cmd"))
	private := join(t, r, "dev:pat:acme-devs", "acme/api")
	private.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+private.id, api.UpdateSessionRequest{Private: new(true)}, nil)
	off := join(t, r, "dev:oscar:acme-devs", "acme/api")
	off.must(http.StatusOK, "PUT", "/api/v1/me/preferences", api.Preferences{Chat: api.PreferenceOff}, nil)
	stopped := join(t, r, "dev:sam:acme-devs", "acme/api")
	stopped.must(http.StatusOK, "POST", "/api/v1/sessions/"+stopped.id+"/end", nil, nil)
	silent := join(t, r, "dev:ida:acme-devs", "acme/api")
	sql(t, r, `UPDATE sessions SET last_seen_at = now() - interval '1 hour' WHERE id = $1`, silent.id)
	settle(r)

	want(t, "repository", alice.presence("repo=acme/api"), sorted(alice.id, bob.id, erin.id)...)
	bob.must(http.StatusForbidden, "GET", "/api/v1/presence?repo=secret/vault", nil, nil)

	carol := r.client(t, "dev:carol")
	carol.must(http.StatusForbidden, "GET", "/api/v1/presence?repo=acme/api", nil, nil)
	carol.must(http.StatusForbidden, "GET", "/api/v1/presence?ticket=PROJ-1", nil, nil)
	alice.must(http.StatusBadRequest, "GET", "/api/v1/presence", nil, nil)
	alice.must(http.StatusBadRequest, "GET", "/api/v1/presence?repo=acme/api&ticket=PROJ-1", nil, nil)

	// ticket: holders only, readable through the repository linked to it
	erin.declare(api.WorkingOn, api.Scope{Kind: api.ScopeTicket, Key: "PROJ-1"})
	q := url.Values{"ticket": {"PROJ-1"}, "session": {alice.id}}.Encode()
	want(t, "ticket not yet linked", alice.presence(q))
	want(t, "own holder", erin.presence("ticket=PROJ-1&session="+erin.id), erin.id)
}

// TestPresenceShowsNothingOfAnUnreadableRepository checks that a holder who
// works in a repository the caller may not read appears as the lookup shows
// a holder, without repository or attributes.
func TestPresenceShowsNothingOfAnUnreadableRepository(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := join(t, r, "dev:alice:acme-devs", "acme/api")
	carol := join(t, r, "dev:carol", "secret/vault")
	sql(t, r, `INSERT INTO responsibilities (session_id, scope_kind, scope_repo, scope_key, kind, origin, expires_at)
		VALUES ($1, 'path', 'acme/api', 'cmd', 'working_on', 'declared', now() + interval '1 hour')`, carol.id)
	var out []api.Presence
	alice.must(http.StatusOK, "GET", "/api/v1/presence?repo=acme/api", nil, &out)
	for _, p := range out {
		if p.Session.ID == carol.id && (p.Session.Repo != "" || len(p.Session.Repos) > 0 || len(p.Session.Attributes) > 0 ||
			p.Session.HarnessSessionID != "") {
			t.Fatalf("shows %+v", p.Session)
		}
	}
	if len(out) != 2 {
		t.Fatalf("presence %+v", out)
	}
}
