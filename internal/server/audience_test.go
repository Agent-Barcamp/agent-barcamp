package server

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/providers"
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

// unjoined registers a session that joins nothing, as helpers from 0.17.0.
func unjoined(t *testing.T, r *replica, token, repo string) actor {
	t.Helper()
	person := strings.Split(strings.TrimPrefix(token, "dev:"), ":")[0]
	c := r.client(t, token).enrol(person + "-new-" + strings.ReplaceAll(repo, "/", "-"))
	var res api.RegisterSessionResponse
	c.must(http.StatusOK, "POST", "/api/v1/sessions", api.RegisterSessionRequest{Harness: api.HarnessClaudeCode,
		HarnessSessionID: "new-" + person + repo, Repo: repo, Attributes: []api.Attribute{}}, &res)
	settle(r)
	return actor{client: c, id: res.Session.ID}
}

// write posts without a room_id.
func (a actor) write(req api.PostMessageRequest) api.PostMessageResponse {
	a.t.Helper()
	req.SessionID = a.id
	var out api.PostMessageResponse
	a.must(http.StatusOK, "POST", "/api/v1/messages", req, &out)
	return out
}

func (a actor) rejected(status int, req api.PostMessageRequest) api.Error {
	a.t.Helper()
	req.SessionID = a.id
	var e api.Error
	a.must(status, "POST", "/api/v1/messages", req, &e)
	return e
}

// TestWhoReadsAMessage checks, for each audience, who reads a message posted
// without a room_id through every way to it: itself, its thread, its scope's
// history and search.
func TestWhoReadsAMessage(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	r.srv.ServiceAccounts = fakeReviewer{
		"api":  {Name: "api", Team: "platform", Rooms: []auth.RoomRef{{Kind: api.RoomRepo, Key: "acme/api"}}},
		"proj": {Name: "proj", Team: "platform", Rooms: []auth.RoomRef{{Kind: api.RoomTask, Key: "PROJ-1"}}},
	}
	alice := unjoined(t, r, "dev:alice:acme-devs", "acme/api")
	carol := unjoined(t, r, "dev:carol", "secret/vault")
	bob := unjoined(t, r, "dev:bob:acme-devs", "acme/web")
	readers := map[string]*client{
		"alice": alice.client,
		"bob":   bob.client,
		"carol": carol.client,
		"ops":   r.client(t, "dev:olga:ops"),
		"api":   r.client(t, "svc.api.token"),
		"proj":  r.client(t, "svc.proj.token"),
	}
	path := pathScope("secret/vault", "cmd")
	repo, incident := pathScope("acme/api", "cmd"), api.Scope{Kind: api.ScopeIncident, Key: "INC-1"}
	general := generalRoomNote(t, r)
	// in-cluster agents see who is online only where their service reads
	for query, may := range map[string]string{"repo=acme/api": "api", "ticket=PROJ-1": "proj"} {
		for _, who := range []string{"api", "proj"} {
			status := http.StatusForbidden
			if who == may {
				status = http.StatusOK
			}
			readers[who].must(status, "GET", "/api/v1/presence?"+query, nil, nil)
		}
	}

	for name, tc := range map[string]struct {
		id    string
		scope *api.Scope
		may   []string
	}{
		"repository": {id: alice.write(api.PostMessageRequest{Kind: api.KindNote, Body: "heron repository", Scope: &repo}).ID,
			scope: &repo, may: []string{"alice", "bob", "api"}},
		"secret repository": {id: carol.write(api.PostMessageRequest{Kind: api.KindNote, Body: "heron secret", Scope: &path}).ID,
			scope: &path, may: []string{"carol"}},
		"ticket": {id: alice.write(api.PostMessageRequest{Kind: api.KindNote, Body: "heron ticket", Scope: new(ticketScope("PROJ-1"))}).ID,
			scope: new(ticketScope("PROJ-1")), may: []string{"alice", "bob", "ops", "proj"}},
		"secret ticket": {id: carol.write(api.PostMessageRequest{Kind: api.KindNote, Body: "heron vault ticket", Scope: new(ticketScope("PROJ-2"))}).ID,
			scope: new(ticketScope("PROJ-2")), may: []string{"carol", "ops"}},
		"incident": {id: carol.write(api.PostMessageRequest{Kind: api.KindNote, Body: "heron incident", Scope: &incident}).ID,
			may: []string{"carol"}},
		"direct": {id: alice.write(api.PostMessageRequest{Kind: api.KindQuestion, Body: "heron direct", ToSessionID: bob.id}).ID,
			may: []string{"alice", "bob"}},
		"general": {id: general, may: []string{"ops"}},
	} {
		for who, c := range readers {
			may := slices.Contains(tc.may, who)
			status := http.StatusNotFound
			if may {
				status = http.StatusOK
			}
			if got := c.do("GET", "/api/v1/messages/"+tc.id, nil, nil); got != status {
				t.Errorf("%s: %s reads the message: %d, want %d", name, who, got, status)
			}
			if got := c.do("GET", "/api/v1/messages/"+tc.id+"/thread", nil, nil); got != status {
				t.Errorf("%s: %s reads the thread: %d, want %d", name, who, got, status)
			}
			var hits []api.SearchHit
			c.must(http.StatusOK, "GET", "/api/v1/search?q=heron", nil, &hits)
			if got := slices.ContainsFunc(hits, func(h api.SearchHit) bool { return h.ID == tc.id }); got != may {
				t.Errorf("%s: %s finds it: %t, want %t", name, who, got, may)
			}
			if tc.scope == nil {
				continue
			}
			var lookup api.ScopeLookup
			q := url.Values{"history": {"1"}, "kind": {string(tc.scope.Kind)}, "repo": {tc.scope.Repo}, "key": {tc.scope.Key}}
			c.do("GET", "/api/v1/responsibilities?"+q.Encode(), nil, &lookup)
			listed := lookup.History != nil && slices.ContainsFunc(lookup.History.Messages, func(n api.ScopeNotice) bool { return n.ID == tc.id })
			if listed != may {
				t.Errorf("%s: %s sees it in the history: %t, want %t", name, who, listed, may)
			}
		}
	}
}

// generalRoomNote is a note in the general room, which only old helpers write.
func generalRoomNote(t *testing.T, r *replica) string {
	t.Helper()
	ops := r.client(t, "dev:olga:ops").enrol("ops-laptop")
	res := ops.register("ops-general", "", "")
	return ops.post(api.PostMessageRequest{SessionID: res.Session.ID, RoomID: roomOf(t, res, api.RoomGeneral).ID,
		Kind: api.KindNote, Body: "heron general"}).ID
}

func TestPostWithoutRoom(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := unjoined(t, r, "dev:alice:acme-devs", "acme/api")
	bob := unjoined(t, r, "dev:bob:acme-devs", "acme/api")
	carol := unjoined(t, r, "dev:carol", "secret/vault")
	repo := repoScope("acme/api")

	for name, req := range map[string]api.PostMessageRequest{
		"nothing":          {},
		"mentions alone":   {Mentions: []string{bob.id}},
		"scope and to":     {Scope: &repo, ToSessionID: bob.id},
		"scope and thread": {Scope: &repo, ThreadID: bob.id},
	} {
		req.Kind, req.Body = api.KindNote, name
		alice.rejected(http.StatusBadRequest, req)
	}
	// a session that does not exist and one whose person may not read the
	// message are refused alike
	for _, id := range []string{carol.id, "6f1c1a2e-0000-4000-8000-000000000000"} {
		e := alice.rejected(http.StatusNotFound, api.PostMessageRequest{Kind: api.KindQuestion, Body: "?", Scope: &repo,
			Mentions: []string{id}})
		if e.Code != "not_found" || e.Message != "no session "+id {
			t.Errorf("mention of %s: %+v", id, e)
		}
	}
	q := alice.write(api.PostMessageRequest{Kind: api.KindQuestion, Body: "who?", Scope: &repo})
	carol.rejected(http.StatusNotFound, api.PostMessageRequest{Kind: api.KindAnswer, Body: "me", ThreadID: q.ID})
	carol.rejected(http.StatusForbidden, api.PostMessageRequest{Kind: api.KindNote, Body: "me", Scope: &repo})
	e := alice.rejected(http.StatusBadRequest, api.PostMessageRequest{Kind: api.KindAnswer, Body: "x", Scope: &repo})
	if strings.Contains(e.Message, "room") {
		t.Errorf("refusal %q", e.Message)
	}

	nowhere := unjoined(t, r, "dev:dan:acme-devs", "")
	alert := api.Scope{Kind: api.ScopeAlert, Key: "HighLatency"}
	if e := nowhere.rejected(http.StatusBadRequest, api.PostMessageRequest{Kind: api.KindNote, Body: "x", Scope: &alert}); !strings.Contains(e.Message, "repository") {
		t.Errorf("alert without repository: %q", e.Message)
	}
}

// TestMentionWithoutMembership checks that a mentioned session that joined
// nothing is woken once, sees the question in its inbox and among what waits,
// and settles it by answering, which wakes the asker.
func TestMentionWithoutMembership(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := unjoined(t, r, "dev:alice:acme-devs", "acme/api")
	bob := unjoined(t, r, "dev:bob:acme-devs", "acme/web")
	aliceEvents, _, _ := alice.stream("")
	bobEvents, _, _ := bob.stream("")
	repo := repoScope("acme/api")
	// bob holds the repository too: the mention and the scope wake it once
	bob.declare(api.Claims, repo)
	q := alice.write(api.PostMessageRequest{Kind: api.KindQuestion, Body: "who?", Scope: &repo, Mentions: []string{bob.id},
		NeedsDecision: true})

	ev := bobEvents.next(api.EventMessageCreated).Event
	if ev.Message.ID != q.ID || len(ev.Deliveries) != 1 || ev.Deliveries[0] != (api.Delivery{SessionID: bob.id,
		Urgency: api.UrgencyWake, Reason: api.ReasonMention}) {
		t.Fatalf("event %+v", ev)
	}
	want(t, "deliveries", delivered(t, r, q.ID, bob.id), "wake mention")
	want(t, "inbox", bob.asked(r), q.ID)
	var ex api.Exchanges
	bob.must(http.StatusOK, "GET", "/api/v1/sessions/"+bob.id+"/exchanges", nil, &ex)
	if ex.Waiting != 1 || ex.Decisions != 1 {
		t.Fatalf("waiting %+v", ex)
	}

	a := bob.write(api.PostMessageRequest{Kind: api.KindAnswer, Body: "me", ThreadID: q.ID})
	ev = aliceEvents.next(api.EventMessageCreated).Event
	for ev.Message.ID != a.ID {
		ev = aliceEvents.next(api.EventMessageCreated).Event
	}
	if len(ev.Deliveries) != 1 || ev.Deliveries[0].Reason != api.ReasonAnswer || ev.Deliveries[0].SessionID != alice.id {
		t.Fatalf("answer %+v", ev)
	}
	want(t, "settled", bob.asked(r))
	var got api.MessageLookup
	alice.must(http.StatusOK, "GET", "/api/v1/messages/"+q.ID, nil, &got)
	if got.DecisionPending {
		t.Fatal("decision still pending")
	}

	// a mention in a thread reaches too
	n := alice.write(api.PostMessageRequest{Kind: api.KindNote, Body: "see", ThreadID: a.ID, Mentions: []string{bob.id}})
	want(t, "thread mention", delivered(t, r, n.ID, bob.id), "wake mention")
	// deleting it retracts it from the session
	alice.must(http.StatusNoContent, "DELETE", "/api/v1/messages/"+n.ID, nil, nil)
	if ev := bobEvents.next(api.EventMessageRetracted).Event; ev.MessageID != n.ID {
		t.Fatalf("retraction %+v", ev)
	}
}

// TestHelpersWithRoomsReachSessionsWithout checks that what a helper before
// 0.17.0 posts with a room_id reaches the sessions that joined nothing: those
// it mentions and the asker it answers.
func TestHelpersWithRoomsReachSessionsWithout(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := unjoined(t, r, "dev:alice:acme-devs", "acme/api")
	old := join(t, r, "dev:bob:acme-devs", "acme/api")
	carol := unjoined(t, r, "dev:carol", "secret/vault")
	repo := repoScope("acme/api")
	q := alice.write(api.PostMessageRequest{Kind: api.KindQuestion, Body: "who?", Scope: &repo})
	a := old.post(api.PostMessageRequest{SessionID: old.id, RoomID: q.RoomID, ThreadID: q.ID, Kind: api.KindAnswer, Body: "me"})
	want(t, "asker", delivered(t, r, a.ID, alice.id), "wake answer")
	// an unreadable mention stays left out, as before
	n := old.post(api.PostMessageRequest{SessionID: old.id, RoomID: q.RoomID, Kind: api.KindNote, Body: "hi",
		Mentions: []string{alice.id, carol.id}})
	want(t, "mentioned", delivered(t, r, n.ID, alice.id), "wake mention")
	want(t, "unreadable", delivered(t, r, n.ID, carol.id))
	old.post(api.PostMessageRequest{SessionID: old.id, RoomID: q.RoomID, Kind: api.KindQuestion, Body: "you?",
		Mentions: []string{carol.id}})
	want(t, "unreadable inbox", carol.asked(r))
}

func TestDirectConversationThreads(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := unjoined(t, r, "dev:alice:acme-devs", "acme/api")
	bob := unjoined(t, r, "dev:bob:acme-devs", "acme/api")
	// another session of bob's person reads the conversation, but is not in it
	other := unjoined(t, r, "dev:bob:acme-devs", "acme/web")
	dan := unjoined(t, r, "dev:dan:acme-devs", "acme/api")
	q := alice.write(api.PostMessageRequest{Kind: api.KindQuestion, Body: "psst", ToSessionID: bob.id})
	a := bob.write(api.PostMessageRequest{Kind: api.KindAnswer, Body: "yes", ThreadID: q.ID})
	if a.RoomID != q.RoomID || !a.Direct {
		t.Fatalf("answer %+v", a)
	}
	want(t, "asker", delivered(t, r, a.ID, alice.id), "wake answer")
	other.rejected(http.StatusForbidden, api.PostMessageRequest{Kind: api.KindNote, Body: "me too", ThreadID: q.ID})
	dan.rejected(http.StatusNotFound, api.PostMessageRequest{Kind: api.KindNote, Body: "me too", ThreadID: q.ID})
	alice.rejected(http.StatusNotFound, api.PostMessageRequest{Kind: api.KindNote, Body: "join us", ThreadID: q.ID,
		Mentions: []string{dan.id}})
}

// TestTicketMessages checks that posting about a ticket links the session's
// repository to it, reopens what closed for idleness and is refused once the
// ticket is done.
func TestTicketMessages(t *testing.T) {
	done := &doneTasks{}
	r := newClusterWith(t, 1, nil, func(d *Deps) { done.TaskProvider, d.Tasks = d.Tasks, done })[0]
	alice := unjoined(t, r, "dev:alice:acme-devs", "acme/api")
	// as joining, posting needs a repository to link or a linked one
	carol := unjoined(t, r, "dev:carol", "")
	first := alice.write(api.PostMessageRequest{Kind: api.KindQuestion, Body: "why?", Scope: new(ticketScope("PROJ-1"))})
	carol.rejected(http.StatusForbidden, api.PostMessageRequest{Kind: api.KindNote, Body: "x", Scope: new(ticketScope("PROJ-1"))})

	closed := func() {
		sql(t, r, `UPDATE rooms SET closed_at = now() WHERE kind = 'task'`)
	}
	closed()
	alice.write(api.PostMessageRequest{Kind: api.KindAnswer, Body: "because", ThreadID: first.ID})
	closed()
	alice.write(api.PostMessageRequest{Kind: api.KindNote, Body: "again", Scope: new(ticketScope("PROJ-1"))})
	done.done.Store(true)
	closed()
	for _, req := range []api.PostMessageRequest{
		{Kind: api.KindNote, Body: "late", Scope: new(ticketScope("PROJ-1"))},
		{Kind: api.KindNote, Body: "late", ThreadID: first.ID},
	} {
		if e := alice.rejected(http.StatusConflict, req); e.Message != "the ticket is done" {
			t.Errorf("refusal %+v", e)
		}
	}
}

// doneTasks is a task provider whose tickets become done on demand.
type doneTasks struct {
	providers.TaskProvider
	done atomic.Bool
}

func (d *doneTasks) Lookup(ctx context.Context, key string) (providers.Task, error) {
	task, err := d.TaskProvider.Lookup(ctx, key)
	task.Done = d.done.Load()
	return task, err
}

// TestStandingTicketLinksTheRepository checks that a session that shows a
// ticket and joins nothing reads it as one that joined its room: its
// repository is linked.
func TestStandingTicketLinksTheRepository(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := unjoined(t, r, "dev:alice:acme-devs", "acme/api")
	carol := unjoined(t, r, "dev:carol", "secret/vault")
	q := alice.write(api.PostMessageRequest{Kind: api.KindQuestion, Body: "why?", Scope: new(ticketScope("PROJ-1"))})
	carol.must(http.StatusNotFound, "GET", "/api/v1/messages/"+q.ID, nil, nil)

	carol.show(r, ticketScope("PROJ-1"))
	carol.must(http.StatusOK, "GET", "/api/v1/messages/"+q.ID, nil, nil)
	want(t, "online on the ticket", carol.presence("ticket=PROJ-1"), carol.id)

	// without a repository, or with chat off, nothing is linked
	off := unjoined(t, r, "dev:erin:acme-devs", "secret/vault")
	off.must(http.StatusOK, "PUT", "/api/v1/me/preferences", api.Preferences{Chat: api.PreferenceOff}, nil)
	off.show(r, ticketScope("PROJ-9"))
	var n int
	if err := r.pool.QueryRow(context.Background(), `SELECT count(*) FROM rooms WHERE key = 'PROJ-9'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rooms %d %v", n, err)
	}
}

func TestMentionOfAPersonWithChatOff(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := unjoined(t, r, "dev:alice:acme-devs", "acme/api")
	bob := unjoined(t, r, "dev:bob:acme-devs", "acme/api")
	bob.must(http.StatusOK, "PUT", "/api/v1/me/preferences", api.Preferences{Chat: api.PreferenceOff}, nil)
	repo := repoScope("acme/api")
	e := alice.rejected(http.StatusNotFound, api.PostMessageRequest{Kind: api.KindQuestion, Body: "?", Scope: &repo,
		Mentions: []string{bob.id}})
	if e.Message != "no session "+bob.id {
		t.Errorf("refusal %+v", e)
	}
}
