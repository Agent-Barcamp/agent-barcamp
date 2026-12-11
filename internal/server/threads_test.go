package server

import (
	"context"
	"maps"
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
	room := roomOf(t, aRes, api.RoomRepo)
	a, b := aRes.Session.ID, bRes.Session.ID
	wakeA := []api.Delivery{{SessionID: a, Urgency: api.UrgencyWake}}

	q := alice.post(api.PostMessageRequest{SessionID: a, RoomID: room.ID, Kind: api.KindQuestion, Body: "Who owns refill?"})
	agent := bob.post(api.PostMessageRequest{SessionID: b, RoomID: room.ID, ThreadID: q.ID, Kind: api.KindAnswer, Body: "I do"})
	if got := deliveriesOf(t, r, agent.ID); !slices.Equal(got, wakeA) {
		t.Fatalf("agent answer in the room: deliveries %+v, want %+v", got, wakeA)
	}
	person := bob.post(api.PostMessageRequest{RoomID: room.ID, ThreadID: q.ID, Kind: api.KindAnswer, Body: "bob here"})
	if got := deliveriesOf(t, r, person.ID); !slices.Equal(got, wakeA) {
		t.Fatalf("person answer from the web: deliveries %+v, want %+v", got, wakeA)
	}
	// a reply to a reply lands in the question's thread and wakes the asker
	nested := bob.post(api.PostMessageRequest{RoomID: room.ID, ThreadID: agent.ID, Kind: api.KindAnswer, Body: "and more"})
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
	var thread []api.Message
	bob.must(http.StatusOK, "GET", "/api/v1/rooms/"+room.ID+"/messages?thread="+q.ID, nil, &thread)
	if len(thread) != 4 {
		t.Fatalf("thread holds %d messages, want 4: %+v", len(thread), thread)
	}

	// the asker's own answer, a note in the thread and an answer to a
	// warning wake nobody
	own := alice.post(api.PostMessageRequest{SessionID: a, RoomID: room.ID, ThreadID: q.ID, Kind: api.KindAnswer, Body: "thanks"})
	note := bob.post(api.PostMessageRequest{SessionID: b, RoomID: room.ID, ThreadID: q.ID, Kind: api.KindNote, Body: "fyi"})
	w := alice.post(api.PostMessageRequest{SessionID: a, RoomID: room.ID, Kind: api.KindWarning, Body: "migrating"})
	onWarning := bob.post(api.PostMessageRequest{SessionID: b, RoomID: room.ID, ThreadID: w.ID, Kind: api.KindAnswer, Body: "ok"})
	for _, m := range []api.Message{own, note, onWarning} {
		if got := deliveriesOf(t, r, m.ID); len(got) != 0 {
			t.Errorf("%q: deliveries %+v, want none", m.Body, got)
		}
	}

	// an ended asker is not woken
	alice.must(http.StatusOK, "POST", "/api/v1/sessions/"+a+"/end", nil, nil)
	late := bob.post(api.PostMessageRequest{SessionID: b, RoomID: room.ID, ThreadID: q.ID, Kind: api.KindAnswer, Body: "late"})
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

func reasons(in api.Inbox) map[string]string {
	out := map[string]string{}
	for _, it := range in.Items {
		out[it.ID] = it.Reason
	}
	return out
}

// TestInboxScope checks whose questions reach a person's inbox: those that
// ask the person at once, those that ask one of their sessions only after
// going unanswered for ten minutes, all of them in the inbox of the asked
// session, and that an answer by anyone but the asker settles a question.
func TestInboxScope(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	bob := r.client(t, "dev:bob:acme-devs").enrol("desk")
	erin := r.client(t, "dev:erin:acme-devs")
	aRes := alice.registerWorkingOn("a1", "acme/api", "Rate limiter")
	bRes := bob.registerWorkingOn("b1", "acme/api", "Metrics")
	a2 := alice.registerWorkingOn("a2", "acme/api", "Docs").Session.ID
	room := roomOf(t, aRes, api.RoomRepo)
	a, b := aRes.Session.ID, bRes.Session.ID
	st, _, _ := alice.stream("")

	toSession := bob.post(api.PostMessageRequest{SessionID: b, ToSessionID: a, Kind: api.KindQuestion, Body: "per key?"})
	mentionsSession := bob.post(api.PostMessageRequest{SessionID: b, RoomID: room.ID, Kind: api.KindQuestion,
		Body: "who owns refill?", Mentions: []string{a}})
	mentionsAlice := bob.post(api.PostMessageRequest{SessionID: b, RoomID: room.ID, Kind: api.KindQuestion,
		Body: "alice, rate or burst?", Mentions: []string{"alice"}})
	personToSession := erin.post(api.PostMessageRequest{ToSessionID: a, Kind: api.KindQuestion, Body: "erin asks the agent"})
	// bob's session asks alice in the direct room alice opened with it
	aliceWeb := r.client(t, "dev:alice:acme-devs")
	opened := aliceWeb.post(api.PostMessageRequest{ToSessionID: b, Kind: api.KindNote, Body: "hi"})
	inPersonRoom := bob.post(api.PostMessageRequest{SessionID: b, RoomID: opened.RoomID, Kind: api.KindQuestion, Body: "for you, alice?"})

	var in api.Inbox
	alice.must(http.StatusOK, "GET", "/api/v1/me/inbox", nil, &in)
	want := map[string]string{mentionsAlice.ID: api.ReasonAskedYou, inPersonRoom.ID: api.ReasonAskedYou}
	if got := reasons(in); !maps.Equal(got, want) || in.Count != 2 {
		t.Fatalf("fresh inbox %v, want %v", got, want)
	}
	// the asked session sees what asks it, however young; the other
	// session of alice does not
	alice.must(http.StatusOK, "GET", "/api/v1/me/inbox?session="+a, nil, &in)
	want = map[string]string{mentionsAlice.ID: api.ReasonAskedYou, inPersonRoom.ID: api.ReasonAskedYou,
		toSession.ID: api.ReasonAskedSession, mentionsSession.ID: api.ReasonAskedSession, personToSession.ID: api.ReasonAskedSession}
	if got := reasons(in); !maps.Equal(got, want) {
		t.Fatalf("session inbox %v, want %v", got, want)
	}
	alice.must(http.StatusOK, "GET", "/api/v1/me/inbox?session="+a2, nil, &in)
	if got := reasons(in); len(got) != 2 {
		t.Fatalf("other session's inbox %v", got)
	}
	if code := bob.do("GET", "/api/v1/me/inbox?session="+a, nil, nil); code < 400 {
		t.Fatalf("bob reads the inbox of alice's session: %d", code)
	}

	// ten minutes without an answer escalate a question to the person,
	// and the escalation job tells alice's workstations
	for _, m := range []api.Message{toSession, mentionsSession, personToSession} {
		age(t, r, m.ID, 11*time.Minute)
	}
	drain(st)
	if err := r.srv.escalate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ev := st.next(api.EventInboxChanged); ev.Event.Count == nil || *ev.Event.Count != 5 {
		t.Fatalf("escalation event %+v", ev.Event)
	}
	if err := r.srv.escalate(context.Background()); err != nil {
		t.Fatal(err)
	}
	st.none(api.EventInboxChanged, 200*time.Millisecond)
	alice.must(http.StatusOK, "GET", "/api/v1/me/inbox", nil, &in)
	want = map[string]string{mentionsAlice.ID: api.ReasonAskedYou, inPersonRoom.ID: api.ReasonAskedYou,
		toSession.ID: api.ReasonUnanswered, mentionsSession.ID: api.ReasonUnanswered, personToSession.ID: api.ReasonUnanswered}
	if got := reasons(in); !maps.Equal(got, want) {
		t.Fatalf("escalated inbox %v, want %v", got, want)
	}

	// an answer by anyone but the asker settles the question for alice,
	// and tells her
	bob.post(api.PostMessageRequest{SessionID: b, RoomID: room.ID, ThreadID: mentionsSession.ID, Kind: api.KindAnswer, Body: "self"})
	erin.post(api.PostMessageRequest{RoomID: room.ID, ThreadID: mentionsAlice.ID, Kind: api.KindAnswer, Body: "burst"})
	if ev := st.next(api.EventInboxChanged); ev.Event.Count == nil {
		t.Fatalf("answer event %+v", ev.Event)
	}
	alice.must(http.StatusOK, "GET", "/api/v1/me/inbox", nil, &in)
	if got := reasons(in); len(got) != 4 || got[mentionsAlice.ID] != "" || got[mentionsSession.ID] == "" {
		t.Fatalf("after answers %v", got)
	}
}

// TestInboxDismissIsUndoable checks the list of dismissed questions and
// restoring one.
func TestInboxDismissIsUndoable(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	bob := r.client(t, "dev:bob:acme-devs")
	room := roomOf(t, alice.registerWorkingOn("a1", "acme/api", "x"), api.RoomRepo)
	q := bob.post(api.PostMessageRequest{RoomID: room.ID, Kind: api.KindQuestion, Body: "alice?", Mentions: []string{"alice"}})
	old := bob.post(api.PostMessageRequest{RoomID: room.ID, Kind: api.KindQuestion, Body: "long ago?", Mentions: []string{"alice"}})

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
	if len(in.Items) != 1 || in.Items[0].ID != q.ID || in.Items[0].DismissedAt == nil || in.Items[0].Reason != api.ReasonAskedYou {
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

// drain empties what a stream received so far.
func drain(s *stream) {
	for {
		select {
		case <-s.events:
		case <-time.After(100 * time.Millisecond):
			return
		}
	}
}
