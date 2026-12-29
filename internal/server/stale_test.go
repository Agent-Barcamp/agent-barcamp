package server

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// waits reports what the asked session a is told waits: its inbox, the
// inbox count of its person and the waiting exchanges, which must agree.
func (a actor) waits(msgID string) bool {
	a.t.Helper()
	var in, all api.Inbox
	a.must(http.StatusOK, "GET", "/api/v1/me/inbox?session="+a.id, nil, &in)
	a.must(http.StatusOK, "GET", "/api/v1/me/inbox", nil, &all)
	var ex api.Exchanges
	a.must(http.StatusOK, "GET", "/api/v1/sessions/"+a.id+"/exchanges", nil, &ex)
	listed := slices.ContainsFunc(in.Items, func(i api.InboxItem) bool { return i.ID == msgID })
	counted := slices.ContainsFunc(all.Items, func(i api.InboxItem) bool { return i.ID == msgID })
	exchanged := slices.ContainsFunc(ex.Items, func(x api.Exchange) bool { return x.ID == msgID && x.Waiting })
	if counted != listed || exchanged != listed {
		a.t.Fatalf("they disagree: inbox %v, person %v, exchanges %v", listed, counted, exchanged)
	}
	return listed
}

func (a actor) ask(to actor, needsDecision bool) api.Message {
	a.t.Helper()
	return a.post(api.PostMessageRequest{SessionID: a.id, ToSessionID: to.id, Kind: api.KindQuestion, Body: "?",
		NeedsDecision: needsDecision})
}

func TestQuestionLeavesWhenAskerStops(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	q, decision := alice.ask(bob, false), alice.ask(bob, true)
	if !bob.waits(q.ID) || !bob.waits(decision.ID) {
		t.Fatal("questions of a running session wait")
	}
	alice.end()
	if bob.waits(q.ID) {
		t.Fatal("the question of a stopped session still waits")
	}
	if !bob.waits(decision.ID) {
		t.Fatal("a pending decision vanished")
	}
	// it stays in its room
	bob.must(http.StatusOK, "GET", "/api/v1/messages/"+q.ID, nil, nil)
	// resumed: a young question comes back
	alice.register("aliceacme/api", "acme/api", "")
	if !bob.waits(q.ID) {
		t.Fatal("the question did not come back with its resumed asker")
	}
	// stopped for its silence, then woken
	silence(t, r, alice.id, "25 hours")
	maintain(t, r)
	if bob.waits(q.ID) {
		t.Fatal("the question of a silently stopped session still waits")
	}
	alice.beat(api.StateIdle)
	if !bob.waits(q.ID) {
		t.Fatal("the question did not come back with its woken asker")
	}
}

// A stopped session has no delivery of the question, yet it counts once the
// session is back.
func TestQuestionToAStoppedSessionCountsWhenItIsBack(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	bob.end()
	direct := alice.ask(bob, false)
	mention := alice.post(api.PostMessageRequest{SessionID: alice.id, Scope: new(repoScope(alice.repo)), Kind: api.KindQuestion, Body: "?",
		Mentions: []string{bob.id}})
	bob.register("bobacme/api", "acme/api", "")
	if !bob.waits(direct.ID) || !bob.waits(mention.ID) {
		t.Fatal("the questions do not wait")
	}
}

func TestQuestionExpiresAfterADay(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	// the month the questions are moved back into may be the previous one
	if err := r.srv.Store.EnsurePartitions(context.Background(), time.Now().AddDate(0, 0, -2), 1); err != nil {
		t.Fatal(err)
	}
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	young, old, decision := alice.ask(bob, false), alice.ask(bob, false), alice.ask(bob, true)
	age(t, r, young.ID, 23*time.Hour)
	age(t, r, old.ID, 25*time.Hour)
	age(t, r, decision.ID, 25*time.Hour)
	if !bob.waits(young.ID) {
		t.Fatal("a question of 23 hours waits")
	}
	if bob.waits(old.ID) {
		t.Fatal("a question of 25 hours still waits")
	}
	if !bob.waits(decision.ID) {
		t.Fatal("a pending decision expired")
	}
}

func TestQuestionSentWhileStopped(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	resume := func() { bob.register("bobacme/api", "acme/api", "") }
	// until is what the inbox and the message say alike
	until := func(q api.Message) *time.Time {
		t.Helper()
		var in api.Inbox
		bob.must(http.StatusOK, "GET", "/api/v1/me/inbox?session="+bob.id, nil, &in)
		i := slices.IndexFunc(in.Items, func(i api.InboxItem) bool { return i.ID == q.ID })
		if i < 0 {
			t.Fatalf("%s is not listed: %+v", q.ID, in.Items)
		}
		var m api.MessageLookup
		bob.must(http.StatusOK, "GET", "/api/v1/messages/"+q.ID+"?session="+bob.id, nil, &m)
		got := in.Items[i].StoppedUntil
		if (got == nil) != (m.StoppedUntil == nil) || got != nil && !got.Equal(*m.StoppedUntil) {
			t.Fatalf("inbox says %v, message says %v", got, m.StoppedUntil)
		}
		return got
	}
	before := alice.ask(bob, false)
	bob.end()
	during := alice.ask(bob, false)
	resume()
	after := alice.ask(bob, false)
	first := until(during)
	if first == nil || first.Before(during.CreatedAt) || first.After(after.CreatedAt) {
		t.Fatalf("sent while stopped: %v", first)
	}
	if u, v := until(before), until(after); u != nil || v != nil {
		t.Fatalf("sent while running: %v, %v", u, v)
	}
	// only the session's person learns when it was stopped
	var m api.MessageLookup
	alice.must(http.StatusOK, "GET", "/api/v1/messages/"+during.ID+"?session="+bob.id, nil, &m)
	if m.StoppedUntil != nil {
		t.Fatalf("another person learns %v", m.StoppedUntil)
	}
	// registering a running session again changes nothing
	resume()
	if got := until(during); got == nil || !got.Equal(*first) {
		t.Fatalf("after a second registration: %v", got)
	}
	// a second stop keeps only its own interval, and marks nothing else
	bob.end()
	second := alice.ask(bob, false)
	resume()
	if until(second) == nil {
		t.Fatal("sent during the second stop: not marked")
	}
	for _, q := range []api.Message{before, during, after} {
		if got := until(q); got != nil {
			t.Fatalf("outside the last stop: %v", got)
		}
	}
	// stopped for its silence and woken by a heartbeat
	silence(t, r, bob.id, "25 hours")
	maintain(t, r)
	third := alice.ask(bob, false)
	bob.beat(api.StateIdle)
	if until(third) == nil {
		t.Fatal("sent while stopped for silence: not marked")
	}
}

func TestQuestionToStoppedSessionTellsTheAsker(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	erin := startActor(t, r, "dev:erin:acme-devs", "acme/api")
	carol := startActor(t, r, "dev:carol:acme-devs", "secret/vault")
	bob.end()
	carol.end()
	send := func(req api.PostMessageRequest) *api.ScopeReach {
		t.Helper()
		req.SessionID, req.Body = alice.id, "?"
		var out api.PostMessageResponse
		alice.must(http.StatusOK, "POST", "/api/v1/messages", req, &out)
		return out.Reach
	}
	stopped := func(reach *api.ScopeReach) []string {
		t.Helper()
		var ids []string
		if reach != nil {
			for _, s := range reach.Stopped {
				if s.StoppedSince == nil {
					t.Fatalf("without the time: %+v", s)
				}
				ids = append(ids, s.SessionID)
			}
		}
		return ids
	}
	got := send(api.PostMessageRequest{ToSessionID: bob.id, Kind: api.KindQuestion})
	want(t, "to a session", stopped(got), bob.id)
	got = send(api.PostMessageRequest{Scope: new(repoScope(alice.repo)), Kind: api.KindQuestion, Mentions: []string{bob.id, erin.id, bob.id}})
	want(t, "mentions", stopped(got), bob.id)
	// a session the asker may not read stays unknown to them
	got = send(api.PostMessageRequest{Scope: new(repoScope(alice.repo)), Kind: api.KindQuestion, Mentions: []string{carol.id}})
	want(t, "unreadable", stopped(got))
	if got := send(api.PostMessageRequest{ToSessionID: bob.id, Kind: api.KindNote}); got != nil {
		t.Fatalf("a note: %+v", got)
	}
}
