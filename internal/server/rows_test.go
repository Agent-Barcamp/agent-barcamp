package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// reasonsOf returns the reason stored with each delivery of a message.
func reasonsOf(t *testing.T, r *replica, msgID string) map[string]api.DeliveryReason {
	t.Helper()
	rows, err := r.pool.Query(context.Background(), `SELECT session_id::text, reason FROM deliveries WHERE message_id = $1`, msgID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]api.DeliveryReason{}
	var (
		id     string
		reason api.DeliveryReason
	)
	if _, err := pgx.ForEachRow(rows, []any{&id, &reason}, func() error {
		out[id] = reason
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDeliveryReasons(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	bob := r.client(t, "dev:bob:acme-devs").enrol("desk")
	aRes := alice.register("a", "acme/api", "")
	a := aRes.Session.ID
	b := bob.register("b", "acme/api", "").Session.ID
	room := roomOf(t, aRes, api.RoomRepo)
	st, _, _ := bob.stream("")
	q := alice.post(api.PostMessageRequest{SessionID: a, RoomID: room.ID, Kind: api.KindQuestion, Body: "mine?"})
	for _, c := range []struct {
		name string
		from *client
		req  api.PostMessageRequest
		to   string
		want api.DeliveryReason
	}{
		{"question to a session", alice, api.PostMessageRequest{SessionID: a, ToSessionID: b, Kind: api.KindQuestion}, b, api.ReasonQuestion},
		{"direct note", alice, api.PostMessageRequest{SessionID: a, ToSessionID: b, Kind: api.KindNote}, b, api.ReasonDirect},
		{"mention", alice, api.PostMessageRequest{SessionID: a, RoomID: room.ID, Kind: api.KindQuestion, Mentions: []string{b}}, b, api.ReasonMention},
		{"warning", alice, api.PostMessageRequest{SessionID: a, RoomID: room.ID, Kind: api.KindWarning}, b, api.ReasonWarning},
		{"answer to the session's question", bob, api.PostMessageRequest{SessionID: b, RoomID: room.ID, Kind: api.KindAnswer, ThreadID: q.ID}, a, api.ReasonAnswer},
	} {
		c.req.Body = c.name
		m := c.from.post(c.req)
		if got := reasonsOf(t, r, m.ID)[c.to]; got != c.want {
			t.Errorf("%s: reason %q, want %q", c.name, got, c.want)
		}
	}
	// the event a helper gets carries the reason
	ev := st.next(api.EventMessageCreated)
	for len(ev.Event.Deliveries) == 0 {
		ev = st.next(api.EventMessageCreated)
	}
	if got := ev.Event.Deliveries[0].Reason; got != api.ReasonQuestion {
		t.Fatalf("event reason %q: %+v", got, ev.Event)
	}
}

func TestSubject(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	aRes := alice.register("a", "acme/api", "")
	room := roomOf(t, aRes, api.RoomRepo)
	req := api.PostMessageRequest{SessionID: aRes.Session.ID, RoomID: room.ID, Kind: api.KindNote, Body: "the details"}
	for _, bad := range []string{strings.Repeat("ü", api.MaxSubject+1), "two\nlines", "bell\a"} {
		req.Subject = bad
		var e api.Error
		alice.must(http.StatusBadRequest, "POST", "/api/v1/messages", req, &e)
		if !strings.Contains(e.Message, "subject") {
			t.Errorf("%q: %+v", bad, e)
		}
	}
	req.Subject = "  " + strings.Repeat("ü", api.MaxSubject) + " "
	if m := alice.post(req); m.Subject != strings.TrimSpace(req.Subject) {
		t.Fatalf("subject %q", m.Subject)
	}
	// search finds a message by words only its subject holds
	req.Subject = "Gooseberry rollout"
	m := alice.post(req)
	var hits []api.SearchHit
	alice.must(http.StatusOK, "GET", "/api/v1/search?q=gooseberry", nil, &hits)
	if len(hits) != 1 || hits[0].ID != m.ID || !strings.Contains(hits[0].Snippet, "**Gooseberry**") {
		t.Fatalf("hits %+v", hits)
	}
}

func TestNeedsDecision(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	bob := r.client(t, "dev:bob:acme-devs").enrol("desk")
	erin := r.client(t, "dev:erin:acme-devs").enrol("tower")
	aRes := alice.register("a", "acme/api", "")
	a := aRes.Session.ID
	b := bob.register("b", "acme/api", "").Session.ID
	e := erin.register("e", "acme/api", "").Session.ID
	room := roomOf(t, aRes, api.RoomRepo)
	for _, bad := range []api.PostMessageRequest{
		{SessionID: a, RoomID: room.ID, Kind: api.KindQuestion},
		{SessionID: a, RoomID: room.ID, Kind: api.KindQuestion, Mentions: []string{a}},
		{SessionID: a, ToSessionID: b, Kind: api.KindWarning},
	} {
		bad.Body, bad.NeedsDecision = "may I?", true
		var got api.Error
		alice.must(http.StatusBadRequest, "POST", "/api/v1/messages", bad, &got)
		if !strings.Contains(got.Message, "needs_decision") {
			t.Errorf("%+v: %+v", bad, got)
		}
	}

	q := alice.post(api.PostMessageRequest{SessionID: a, RoomID: room.ID, Kind: api.KindQuestion,
		Body: "may I force-push?", Subject: "Force-push?", Mentions: []string{b}, NeedsDecision: true})
	open := func(want bool) {
		t.Helper()
		var lookup api.MessageLookup
		bob.must(http.StatusOK, "GET", "/api/v1/messages/"+q.ID, nil, &lookup)
		var exchanges api.Exchanges
		bob.must(http.StatusOK, "GET", "/api/v1/sessions/"+b+"/exchanges?summary=1", nil, &exchanges)
		var inbox api.Inbox
		bob.must(http.StatusOK, "GET", "/api/v1/me/inbox?session="+b, nil, &inbox)
		listed := slices.ContainsFunc(inbox.Items, func(i api.InboxItem) bool {
			return i.ID == q.ID && i.NeedsDecision && i.Subject == "Force-push?"
		})
		n := 0
		if want {
			n = 1
		}
		if !lookup.NeedsDecision || lookup.DecisionPending != want || exchanges.Decisions != n || listed != want {
			t.Fatalf("open %v: lookup %v/%v, decisions %d, listed %v", want, lookup.NeedsDecision, lookup.DecisionPending, exchanges.Decisions, listed)
		}
	}
	open(true)
	// putting it aside does not close it
	bob.must(http.StatusNoContent, "POST", "/api/v1/me/inbox/"+q.ID+"/dismiss", nil, nil)
	open(true)
	// nor does an answer from a session that was not asked
	erin.post(api.PostMessageRequest{SessionID: e, RoomID: room.ID, ThreadID: q.ID, Kind: api.KindAnswer, Body: "sure"})
	open(true)
	bob.post(api.PostMessageRequest{SessionID: b, RoomID: room.ID, ThreadID: q.ID, Kind: api.KindAnswer, Body: "no"})
	open(false)
}

// TestRetractionRemovesSubject checks that a deletion takes the subject with
// the body: from the message, search and the turns it was uploaded in.
func TestRetractionRemovesSubject(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	ctx := context.Background()
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	bob := r.client(t, "dev:bob:acme-devs").enrol("desk")
	a := alice.register("a", "acme/api", "").Session.ID
	b := bob.register("b", "acme/api", "").Session.ID
	const subject = "Rotate the gooseberry deploy key today"
	m := alice.post(api.PostMessageRequest{SessionID: a, ToSessionID: b, Kind: api.KindQuestion,
		Subject: subject, Body: "it leaked in the CI logs, please rotate it"})
	bob.must(http.StatusNoContent, "PUT", turnPath(b, 1), turnBody(1, te("t", `{"subject":"`+subject+`"}`)), nil)
	alice.must(http.StatusNoContent, "DELETE", "/api/v1/messages/"+m.ID, nil, nil)
	if more, err := r.srv.retractOnce(ctx); err != nil || !more {
		t.Fatalf("retractOnce: %v %v", more, err)
	}
	var turns []api.Turn
	bob.must(http.StatusOK, "GET", "/api/v1/sessions/"+b+"/turns", nil, &turns)
	if len(turns) != 1 || strings.Contains(turns[0].Entries[0].Content, "gooseberry") {
		t.Fatalf("turns %+v", turns)
	}
	var hits []api.SearchHit
	bob.must(http.StatusOK, "GET", "/api/v1/search?q=gooseberry", nil, &hits)
	var rows int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM messages WHERE subject <> ''`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 || rows != 0 {
		t.Fatalf("hits %+v, rows %d", hits, rows)
	}
}
