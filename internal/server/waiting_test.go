package server

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// asked are the ids of the questions that wait for an answer from the
// session.
func (a actor) asked(r *replica) []string {
	a.t.Helper()
	settle(r)
	var in api.Inbox
	a.must(http.StatusOK, "GET", "/api/v1/me/inbox?session="+a.id, nil, &in)
	out := []string{}
	for _, it := range in.Items {
		if it.Type == api.InboxQuestion {
			out = append(out, it.ID)
		}
	}
	return out
}

// waits is the waiting count of the session's exchanges.
func (a actor) open() int {
	a.t.Helper()
	var out api.Exchanges
	a.must(http.StatusOK, "GET", "/api/v1/sessions/"+a.id+"/exchanges?summary=1", nil, &out)
	return out.Waiting
}

// delivered are the urgency and reason of the message's deliveries to the
// session.
func delivered(t *testing.T, r *replica, msg, session string) []string {
	t.Helper()
	settle(r)
	var out []string
	if err := r.pool.QueryRow(context.Background(), `SELECT COALESCE(array_agg(urgency || ' ' || reason), '{}')
		FROM deliveries WHERE message_id = $1 AND session_id = $2`, msg, session).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func waiting(t *testing.T, got api.PostMessageResponse) {
	t.Helper()
	if got.Reach == nil || !got.Reach.Waiting || !got.Reach.NobodyResponsible && len(got.Reach.Stopped) == 0 || len(got.Reach.Sessions) != 0 {
		t.Fatalf("not waiting: %+v", got.Reach)
	}
}

func three(t *testing.T) (r *replica, alice, bob, dave actor) {
	r = newCluster(t, 1, nil)[0]
	alice = startActor(t, r, "dev:alice:acme-devs", "acme/api")
	bob = startActor(t, r, "dev:bob:acme-devs", "acme/api")
	dave = startActor(t, r, "dev:dave:acme-devs", "acme/api")
	return
}

func TestQuestionWaitsForTheNextHolder(t *testing.T) {
	r, alice, bob, dave := three(t)
	alert := api.Scope{Kind: api.ScopeAlert, Key: "DiskFull"}
	q := alice.say(api.KindQuestion, "who has it?", alert)
	waiting(t, q)
	if n := alice.open(); n != 1 {
		t.Fatalf("the asker waits for %d", n)
	}
	// its author holding the scope is nobody to ask
	alice.declare(api.Claims, alert)
	want(t, "the author", alice.asked(r))
	// reviewing is not responsible for it
	bob.declare(api.Reviewing, alert)
	want(t, "a reviewer", bob.asked(r))

	bob.declare(api.Claims, alert)
	want(t, "the next holder", bob.asked(r), q.ID)
	want(t, "woken", delivered(t, r, q.ID, bob.id), "wake claim")
	dave.declare(api.Claims, alert)
	want(t, "handed out once", dave.asked(r))
	if n := alice.open(); n != 1 {
		t.Fatalf("the asker waits for %d", n)
	}
	var x api.Exchanges
	bob.must(http.StatusOK, "GET", "/api/v1/sessions/"+bob.id+"/exchanges", nil, &x)
	if x.Waiting != 1 || len(x.Items) != 1 || x.Items[0].ID != q.ID {
		t.Fatalf("bob's exchanges %+v", x)
	}
	bob.post(api.PostMessageRequest{SessionID: bob.id, Kind: api.KindAnswer, Body: "me", ThreadID: q.ID})
	want(t, "answered", bob.asked(r))
	if n := alice.open(); n != 0 {
		t.Fatalf("the asker waits for %d", n)
	}
}

func TestQuestionWaitsForATouchOrAStandingRow(t *testing.T) {
	r, alice, bob, dave := three(t)
	file, branch, ticket := pathScope("acme/api", "ci/a.yml"), branchScope("acme/api", "x"), ticketScope("ACME-7")
	onFile := alice.say(api.KindQuestion, "who edits it?", pathScope("acme/api", "ci"))
	waiting(t, onFile)
	onBranch := alice.say(api.KindQuestion, "who is on x?", branch)
	waiting(t, onBranch)
	onTicket := alice.say(api.KindQuestion, "who is on 7?", ticket)
	waiting(t, onTicket)

	bob.touch(false, file)
	want(t, "a touch that records nothing", bob.asked(r))
	bob.touch(true, file)
	want(t, "a recorded touch", bob.asked(r), onFile.ID)
	dave.show(r, branch)
	want(t, "a standing branch", dave.asked(r), onBranch.ID)

	// a session that starts on the ticket
	erin := startActor(t, r, "dev:erin:acme-devs", "acme/api")
	list := []api.Scope{ticket}
	erin.must(http.StatusOK, "POST", "/api/v1/sessions", api.RegisterSessionRequest{Harness: api.HarnessClaudeCode,
		HarnessSessionID: "erinacme/api", Repo: "acme/api", Scopes: &list}, nil)
	want(t, "a session start", erin.asked(r), onTicket.ID)
}

func TestWholeRepositoryQuestionWaitsForOneWhoSaysItHoldsIt(t *testing.T) {
	r, alice, bob, dave := three(t)
	q := alice.say(api.KindQuestion, "who has all of it?", repoScope("acme/api"))
	waiting(t, q)
	// neither the repository every session has nor a file in it
	bob.update(r, api.UpdateSessionRequest{})
	bob.touch(true, pathScope("acme/api", "Makefile"))
	want(t, "derived", bob.asked(r))
	dave.declare(api.WorkingOn, repoScope("acme/api"))
	want(t, "declared working_on", dave.asked(r), q.ID)
	want(t, "woken", delivered(t, r, q.ID, dave.id), "wake scope")
	// and when it is posted afterwards
	after := alice.say(api.KindQuestion, "and now?", repoScope("acme/api"))
	want(t, "asked", reached(after.Reach), dave.id+" wake")
}

func TestWaitingQuestionFollowsThePermissionRules(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	erin := startActor(t, r, "dev:erin:acme-devs", "secret/x")
	carol := startActor(t, r, "dev:carol", "secret/x")
	alert := api.Scope{Kind: api.ScopeAlert, Key: "DiskFull"}
	// carol may not read bob's room
	q := bob.say(api.KindQuestion, "who has it?", alert)
	waiting(t, q)
	carol.declare(api.Claims, alert)
	want(t, "a holder who may not read the room", carol.asked(r))
	// erin reads it, but bob may not see what erin holds in secret/x
	hidden := erin.say(api.KindQuestion, "who?", alert)
	want(t, "asked", reached(hidden.Reach), carol.id+" wake")
	erin.declare(api.Claims, alert)
	want(t, "a responsibility the sender may not see", erin.asked(r))
}

func TestWaitingQuestionWaitsAgainAndEndsWithItsAsker(t *testing.T) {
	r, alice, bob, dave := three(t)
	erin := startActor(t, r, "dev:erin:acme-devs", "acme/api")
	alert := api.Scope{Kind: api.ScopeAlert, Key: "DiskFull"}
	q := alice.say(api.KindQuestion, "who has it?", alert)
	// asked a day after it was posted, it is asked for a day from then
	sql(t, r, `UPDATE messages SET created_at = now() - interval '25 hours' WHERE id = $1`, q.ID)
	if n := alice.open(); n != 1 {
		t.Fatalf("waiting a day: %d", n)
	}
	bob.declare(api.Claims, alert)
	want(t, "after a day", bob.asked(r), q.ID)

	// the holder stops without answering
	bob.end()
	dave.declare(api.Claims, alert)
	want(t, "the one after", dave.asked(r), q.ID)
	want(t, "no longer the stopped one's", delivered(t, r, q.ID, bob.id))

	// the asker stops
	dave.end()
	alice.end()
	erin.declare(api.Claims, alert)
	want(t, "nobody to answer", erin.asked(r))
}

func TestQuestionWaitsBesideStoppedClaimants(t *testing.T) {
	r, alice, bob, dave := three(t)
	alert := api.Scope{Kind: api.ScopeAlert, Key: "DiskFull"}
	bob.declare(api.Claims, alert)
	bob.end()
	sql(t, r, `INSERT INTO responsibilities (session_id, scope_kind, scope_key, kind, origin, expires_at)
		VALUES ($1, 'alert', 'DiskFull', 'claims', 'declared', now() + interval '1 day')`, bob.id)
	q := alice.say(api.KindQuestion, "who has it?", alert)
	waiting(t, q)
	if len(q.Reach.Stopped) != 1 || q.Reach.Stopped[0].SessionID != bob.id {
		t.Fatalf("stopped %+v", q.Reach.Stopped)
	}
	dave.declare(api.Claims, alert)
	want(t, "the next holder", dave.asked(r), q.ID)
}

// A question that a mention took to a running session does not wait.
func TestMentionedQuestionDoesNotWait(t *testing.T) {
	r, alice, bob, dave := three(t)
	alert := api.Scope{Kind: api.ScopeAlert, Key: "DiskFull"}
	q := alice.say(api.KindQuestion, "who has it?", alert, bob.id)
	if q.Reach.Waiting {
		t.Fatalf("waits: %+v", q.Reach)
	}
	dave.declare(api.Claims, alert)
	want(t, "not asked again", dave.asked(r))
}

func TestWaitingQuestionGoesToOneOfTwoAtOnce(t *testing.T) {
	cluster := newCluster(t, 2, nil)
	alice := startActor(t, cluster[0], "dev:alice:acme-devs", "acme/api")
	bob := startActor(t, cluster[0], "dev:bob:acme-devs", "acme/api")
	dave := startActor(t, cluster[1], "dev:dave:acme-devs", "acme/api")
	for i := range 5 {
		sc := api.Scope{Kind: api.ScopeAlert, Key: "A" + string(rune('a'+i))}
		q := alice.say(api.KindQuestion, "who has it?", sc)
		// two working_on: the second claim would be asked at post time
		var wg sync.WaitGroup
		for _, a := range []actor{bob, dave} {
			wg.Go(func() { a.declare(api.WorkingOn, sc) })
		}
		wg.Wait()
		settle(cluster[0])
		settle(cluster[1])
		got := slices.Concat(delivered(t, cluster[0], q.ID, bob.id), delivered(t, cluster[0], q.ID, dave.id))
		want(t, "handed out once", got, "wake scope")
	}
}

// A holder whose responsibility is committed while the question is stored,
// too late for the post to resolve it and too early to find the question,
// still gets it.
func TestHolderAppearingWhileTheQuestionIsStored(t *testing.T) {
	r, alice, bob, _ := three(t)
	alert := api.Scope{Kind: api.ScopeAlert, Key: "DiskFull"}
	ctx := context.Background()
	// hold the event lock, which the post takes after it resolved the scope
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtext(current_schema()), 2)`); err != nil {
		t.Fatal(err)
	}
	posted := make(chan api.PostMessageResponse)
	go func() { posted <- alice.say(api.KindQuestion, "who has it?", alert) }()
	waitFor(t, func() bool {
		var n int
		err := r.pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
			AND classid = hashtext(current_schema())::oid`).Scan(&n)
		return err == nil && n > 0
	})
	bob.declare(api.Claims, alert)
	settle(r)
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock(hashtext(current_schema()), 2)`); err != nil {
		t.Fatal(err)
	}
	q := <-posted
	if q.Reach.Waiting {
		t.Fatalf("still waiting: %+v", q.Reach)
	}
	want(t, "told the asker", reached(q.Reach), bob.id+" wake")
	want(t, "asked", bob.asked(r), q.ID)
}

func TestHolderIsToldOfPinsWithoutTouching(t *testing.T) {
	r, alice, bob, _ := three(t)
	ticket, file := ticketScope("ACME-7"), pathScope("acme/api", "Makefile")
	note := alice.say(api.KindNote, "read this first", ticket)
	onFile := alice.say(api.KindNote, "about a file", file)
	var repoPins []string
	for range startPins + 2 {
		repoPins = append(repoPins, alice.say(api.KindNote, "about all of it", repoScope("acme/api")).ID)
	}

	bob.show(r, ticket)
	want(t, "a standing ticket", delivered(t, r, note.ID, bob.id), "boundary scope")
	bob.show(r, ticket)
	want(t, "once", delivered(t, r, note.ID, bob.id), "boundary scope")
	if got := bob.touch(false, ticket); slices.ContainsFunc(got.Notices, func(n api.ScopeNotice) bool { return n.ID == note.ID }) {
		t.Fatalf("told again at a touch: %+v", got.Notices)
	}

	// a session start: the newest pins about exactly the repository
	erin := startActor(t, r, "dev:erin:acme-devs", "acme/api")
	var told []string
	for _, id := range repoPins {
		if len(delivered(t, r, id, erin.id)) > 0 {
			told = append(told, id)
		}
	}
	want(t, "at the start", told, repoPins[2:]...)
	want(t, "not those on paths", delivered(t, r, onFile.ID, erin.id))
}

// A repeated key answers the first message, whatever the repeat says.
func TestRepeatedPostOfAWaitingQuestion(t *testing.T) {
	_, alice, _, _ := three(t)
	sc := api.Scope{Kind: api.ScopeAlert, Key: "DiskFull"}
	req := api.PostMessageRequest{SessionID: alice.id, Kind: api.KindQuestion, Body: "who?", Scope: &sc}
	first := alice.post(req, "Idempotency-Key", "k1")
	var again api.PostMessageResponse
	alice.must(http.StatusOK, "POST", "/api/v1/messages", req, &again, "Idempotency-Key", "k1")
	if again.ID != first.ID || !again.Reach.Waiting {
		t.Fatalf("repeat %+v", again)
	}
	req.Scope, req.Body = new(repoScope("acme/api")), "something else"
	alice.must(http.StatusOK, "POST", "/api/v1/messages", req, &again, "Idempotency-Key", "k1")
}

// A stream that starts without a cursor, as a helper's first one does,
// brings what the workstation's sessions were told before it opened.
func TestFirstStreamBringsEarlierWarnings(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	warned := alice.say(api.KindWarning, "GetUserProfile is renamed", repoScope("acme/api"))
	want(t, "reach", reached(warned.Reach), bob.id+" boundary")

	stream, _, _ := bob.stream("")
	ev := stream.next(api.EventMessageCreated)
	if ev.Event.Message.ID != warned.ID {
		t.Fatalf("event %+v", ev.Event)
	}
	want(t, "deliveries", ev.Event.Deliveries, api.Delivery{SessionID: bob.id, Urgency: api.UrgencyBoundary, Reason: api.ReasonScope})
}
