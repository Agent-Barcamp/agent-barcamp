package server

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// deliveriesOf returns the deliveries the server stored for a message.
func deliveriesOf(t *testing.T, r *replica, msgID string) []api.Delivery {
	t.Helper()
	rows, err := r.pool.Query(context.Background(), `SELECT session_id, urgency FROM deliveries
		WHERE message_id = $1 ORDER BY session_id`, msgID)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (api.Delivery, error) {
		var d api.Delivery
		err := row.Scan(&d.SessionID, &d.Urgency)
		return d, err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestAnswersWakeTheAsker checks that an answer in a question's thread
// wakes the session that asked, whoever answers and from where: an agent
// in a room without mentions, a person from the web, and a reply to a
// reply. The asker's own answers do not wake it.
func TestAnswersWakeTheAsker(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	bob := r.client(t, "dev:bob:acme-devs")
	aRes := alice.registerWorkingOn("a1", "acme/api", "Rate limiter")
	bRes := bob.registerWorkingOn("b1", "acme/api", "Metrics")
	a, b := aRes.Session.ID, bRes.Session.ID
	wakeA := []api.Delivery{{SessionID: a, Urgency: api.UrgencyWake}}

	q := alice.post(api.PostMessageRequest{SessionID: a, Scope: new(repoScope("acme/api")), Kind: api.KindQuestion, Body: "Who owns refill?"})
	agent := bob.post(api.PostMessageRequest{SessionID: b, ThreadID: q.ID, Kind: api.KindAnswer, Body: "I do"})
	if got := deliveriesOf(t, r, agent.ID); !slices.Equal(got, wakeA) {
		t.Fatalf("agent answer in the room: deliveries %+v, want %+v", got, wakeA)
	}
	bob.must(http.StatusBadRequest, "POST", "/api/v1/messages", api.PostMessageRequest{ThreadID: q.ID, Kind: api.KindAnswer, Body: "personal reply"}, nil)
	// a reply to a reply lands in the question's thread and wakes the asker
	nested := bob.fixturePost(api.PostMessageRequest{ThreadID: agent.ID, Kind: api.KindAnswer, Body: "and more"})
	if nested.ThreadID != q.ID {
		t.Fatalf("reply to a reply has thread %s, want the root %s", nested.ThreadID, q.ID)
	}
	if got := deliveriesOf(t, r, nested.ID); !slices.Equal(got, wakeA) {
		t.Fatalf("answer to a reply: deliveries %+v, want %+v", got, wakeA)
	}
	var stored api.Message
	bob.must(http.StatusOK, "GET", "/api/v1/messages/"+nested.ID, nil, &stored)
	if stored.ThreadID != q.ID {
		t.Fatalf("stored thread %s, want %s", stored.ThreadID, q.ID)
	}
	thread := bob.thread(q.ID, "").Messages
	if len(thread) != 3 {
		t.Fatalf("thread holds %d messages, want 3: %+v", len(thread), thread)
	}

	// the asker's own answer, a note in the thread and an answer to a
	// warning wake nobody
	own := alice.post(api.PostMessageRequest{SessionID: a, ThreadID: q.ID, Kind: api.KindAnswer, Body: "thanks"})
	note := bob.post(api.PostMessageRequest{SessionID: b, ThreadID: q.ID, Kind: api.KindNote, Body: "fyi"})
	w := alice.post(api.PostMessageRequest{SessionID: a, Scope: new(repoScope("acme/api")), Kind: api.KindWarning, Body: "migrating"})
	onWarning := bob.post(api.PostMessageRequest{SessionID: b, ThreadID: w.ID, Kind: api.KindAnswer, Body: "ok"})
	for _, m := range []api.Message{own, note, onWarning} {
		if got := deliveriesOf(t, r, m.ID); len(got) != 0 {
			t.Errorf("%q: deliveries %+v, want none", m.Body, got)
		}
	}

	// an ended asker is not woken
	alice.must(http.StatusOK, "POST", "/api/v1/sessions/"+a+"/end", nil, nil)
	late := bob.post(api.PostMessageRequest{SessionID: b, ThreadID: q.ID, Kind: api.KindAnswer, Body: "late"})
	if got := deliveriesOf(t, r, late.ID); len(got) != 0 {
		t.Fatalf("answer to an ended session: deliveries %+v", got)
	}
}

// age moves a message back in time by d.
func age(t *testing.T, r *replica, msgID string, d time.Duration) {
	t.Helper()
	if _, err := r.pool.Exec(context.Background(), `UPDATE messages SET created_at = created_at - $2::interval
		WHERE id = $1`, msgID, d.String()); err != nil {
		t.Fatal(err)
	}
}

func TestInboxScope(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	bob := r.client(t, "dev:bob:acme-devs").enrol("desk")
	erin := r.client(t, "dev:erin:acme-devs")
	aRes := alice.registerWorkingOn("a1", "acme/api", "Rate limiter")
	bRes := bob.registerWorkingOn("b1", "acme/api", "Metrics")
	a2 := alice.registerWorkingOn("a2", "acme/api", "Docs").Session.ID
	a, b := aRes.Session.ID, bRes.Session.ID
	toSession := bob.post(api.PostMessageRequest{SessionID: b, ToSessionID: a, Kind: api.KindQuestion, Body: "per key?"})
	mentionsSession := bob.post(api.PostMessageRequest{SessionID: b, Scope: new(repoScope("acme/api")), Kind: api.KindQuestion,
		Body: "who owns refill?", Mentions: []string{a}})
	e := erin.registerWorkingOn("e", "acme/api", "test").Session.ID
	bob.must(400, "POST", "/api/v1/messages", api.PostMessageRequest{SessionID: b, Scope: new(repoScope("acme/api")), Kind: api.KindQuestion, Body: "hi", Mentions: []string{"alice"}}, nil)
	var in api.Inbox
	check := func(session string, n int) {
		t.Helper()
		alice.must(200, "GET", "/api/v1/me/inbox?session="+session, nil, &in)
		if in.Count != n {
			t.Fatalf("session %s got %+v", session, in)
		}
		for _, item := range in.Items {
			if item.Reason != api.ReasonAskedSession {
				t.Fatal(item)
			}
		}
	}
	check(a, 2)
	check(a2, 0)
	if code := bob.do("GET", "/api/v1/me/inbox?session="+a, nil, nil); code < 400 {
		t.Fatal(code)
	}
	age(t, r, toSession.ID, 11*time.Minute)
	check(a, 2)
	check(a2, 0)
	bob.post(api.PostMessageRequest{SessionID: b, ThreadID: mentionsSession.ID, Kind: api.KindAnswer, Body: "self"})
	check(a, 2)
	erin.post(api.PostMessageRequest{SessionID: e, ThreadID: mentionsSession.ID, Kind: api.KindAnswer, Body: "burst"})
	check(a, 1)
	if _, err := r.srv.Store.EndSession(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	check("", 0)
}

// TestInboxSkipsSilentSessions checks that a question to a session that
// went silent without ending, its process killed or its machine gone,
// leaves the inbox, and comes back once the session is heard from again.
func TestInboxSkipsSilentSessions(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	bob := r.client(t, "dev:bob:acme-devs").enrol("desk")
	a := alice.registerWorkingOn("a1", "acme/api", "Rate limiter").Session.ID
	b := bob.registerWorkingOn("b1", "acme/api", "Metrics").Session.ID
	q := bob.post(api.PostMessageRequest{SessionID: b, ToSessionID: a, Kind: api.KindQuestion, Body: "per key?"})
	var in api.Inbox
	check := func(want []string) {
		t.Helper()
		alice.must(200, "GET", "/api/v1/me/inbox", nil, &in)
		if got := inboxIDs(in); !slices.Equal(got, want) || in.Count != len(want) {
			t.Fatalf("inbox %v (count %d), want %v", got, in.Count, want)
		}
	}
	check([]string{q.ID})
	if _, err := r.pool.Exec(context.Background(), `UPDATE sessions SET last_seen_at = now() - interval '11 days'
		WHERE id = $1`, a); err != nil {
		t.Fatal(err)
	}
	check(nil)
	st := api.StateIdle
	alice.must(200, "PATCH", "/api/v1/sessions/"+a, api.UpdateSessionRequest{State: &st}, nil)
	check([]string{q.ID})
}

// TestInboxDismiss// TestInboxDismissIsUndoable checks the list of dismissed questions and
// restoring one.
func TestInboxDismissIsUndoable(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	bob := r.client(t, "dev:bob:acme-devs")
	ar := alice.registerWorkingOn("a1", "acme/api", "x")
	q := bob.fixturePost(api.PostMessageRequest{Scope: new(repoScope("acme/api")), Kind: api.KindQuestion, Body: "alice?", Mentions: []string{ar.Session.ID}})
	old := bob.fixturePost(api.PostMessageRequest{Scope: new(repoScope("acme/api")), Kind: api.KindQuestion, Body: "long ago?", Mentions: []string{ar.Session.ID}})

	alice.must(http.StatusNoContent, "POST", "/api/v1/me/inbox/"+q.ID+"/dismiss", nil, nil)
	alice.must(http.StatusNoContent, "POST", "/api/v1/me/inbox/"+old.ID+"/dismiss", nil, nil)
	if _, err := r.pool.Exec(context.Background(), `UPDATE inbox_dismissals SET dismissed_at = now() - interval '31 days'
		WHERE message_id = $1`, old.ID); err != nil {
		t.Fatal(err)
	}
	var in api.Inbox
	alice.must(http.StatusOK, "GET", "/api/v1/me/inbox", nil, &in)
	if len(in.Items) != 0 {
		t.Fatalf("inbox after dismissal %+v", in)
	}
	alice.must(http.StatusOK, "GET", "/api/v1/me/inbox?dismissed=1", nil, &in)
	if len(in.Items) != 1 || in.Items[0].ID != q.ID || in.Items[0].DismissedAt == nil || in.Items[0].Reason != api.ReasonAskedSession {
		t.Fatalf("dismissed list %+v", in)
	}
	alice.must(http.StatusNoContent, "POST", "/api/v1/me/inbox/"+q.ID+"/restore", nil, nil)
	alice.must(http.StatusNoContent, "POST", "/api/v1/me/inbox/"+q.ID+"/restore", nil, nil)
	in = api.Inbox{} // a decode keeps fields the answer leaves out
	alice.must(http.StatusOK, "GET", "/api/v1/me/inbox", nil, &in)
	if len(in.Items) != 1 || in.Items[0].ID != q.ID || in.Items[0].DismissedAt != nil {
		t.Fatalf("inbox after restore %+v", in)
	}
	alice.must(http.StatusOK, "GET", "/api/v1/me/inbox?dismissed=1", nil, &in)
	if len(in.Items) != 0 {
		t.Fatalf("dismissed list after restore %+v", in)
	}
	alice.must(http.StatusBadRequest, "POST", "/api/v1/me/inbox/"+api.HeldTurnID(q.ID, 1)+"/restore", nil, nil)
	alice.must(http.StatusNotFound, "POST", "/api/v1/me/inbox/00000000-0000-0000-0000-000000000000/restore", nil, nil)
	alice.must(http.StatusBadRequest, "GET", "/api/v1/me/inbox?dismissed=maybe", nil, nil)
}

// TestPostsWakeTheSessionsTheyMention checks that a session's post wakes the
// sessions it mentions.
func TestPostsWakeTheSessionsTheyMention(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	bob := r.client(t, "dev:bob:acme-devs")
	bRes := bob.registerWorkingOn("b1", "acme/api", "Metrics")

	m := alice.fixturePost(api.PostMessageRequest{Scope: new(repoScope("acme/api")), Kind: api.KindQuestion, Body: "bob's agent, why?",
		Mentions: []string{bRes.Session.ID}})
	if len(m.MentionHandles) != 1 || m.MentionHandles[0] != bRes.Session.SessionHandle {
		t.Fatal(m)
	}
	if got := deliveriesOf(t, r, m.ID); !slices.Equal(got, []api.Delivery{{SessionID: bRes.Session.ID, Urgency: api.UrgencyWake}}) {
		t.Fatalf("mention deliveries %+v", got)
	}
}
