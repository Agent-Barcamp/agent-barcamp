package agent

import (
	"context"
	"os"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
)

func (h *testHelper) status(t *testing.T, hsid string) api.Status {
	t.Helper()
	var st api.Status
	if err := h.local.Do(context.Background(), "GET", "/v1/status?harness_session_id="+hsid, nil, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// The status's for_you follows the person's inbox: read once when the
// event stream connects, then kept current by inbox.changed events. The
// inbox and its dismissals pass through to the server.
func TestForYouFollowsTheInbox(t *testing.T) {
	srv := fake.New(t)
	other := srv.AddSession("alice", api.HarnessCodex, "acme/api")
	bob := srv.AddSession("bob", api.HarnessCodex, "acme/api")
	// asked before the helper runs: only the read at connect finds it
	srv.Post(bob.Owner, api.PostMessageRequest{SessionID: bob.ID, ToSessionID: other.ID, Kind: api.KindQuestion, Body: "Who owns the rate limiter?"})
	srv.ForgetEvents()

	h := startHelper(t, srv, nil)
	eventually(t, "one item for you", func() bool { return h.status(t, "unknown").ForYou == 1 })
	if srv.InboxReads() == 0 {
		t.Fatal("the helper never read the inbox")
	}

	general := ""
	for _, r := range srv.Rooms() {
		if r.Kind == api.RoomGeneral {
			general = r.ID
		}
	}
	asked := srv.Post(bob.Owner, api.PostMessageRequest{SessionID: bob.ID, RoomID: general, Kind: api.KindQuestion, Body: "Alice, is the migration done?", Mentions: []string{other.ID}})
	eventually(t, "two items for you", func() bool { return h.status(t, "unknown").ForYou == 2 })

	var inbox fake.Inbox
	if err := h.local.Do(context.Background(), "GET", "/v1/inbox", nil, &inbox); err != nil {
		t.Fatal(err)
	}
	if inbox.Count != 2 || len(inbox.Items) != 2 || inbox.Items[0].ID != asked.ID || inbox.Items[0].Body != "Alice, is the migration done?" {
		t.Fatalf("inbox = %+v", inbox)
	}
	direct := inbox.Items[1]

	if err := h.local.Do(context.Background(), "POST", "/v1/inbox/"+direct.ID+"/dismiss", nil, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "one item after the dismissal", func() bool { return h.status(t, "unknown").ForYou == 1 })
	if got := srv.Dismissals("alice"); len(got) != 1 || got[0] != direct.ID {
		t.Fatalf("dismissals = %q", got)
	}

	// An answer by a session clears the question.
	writer := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "writer"})
	answer := api.PostMessageRequest{SessionID: writer.Session.ID, RoomID: general, Kind: api.KindAnswer, ThreadID: inbox.Items[0].ThreadID, Body: "Yes, since Monday."}
	if err := h.local.Do(context.Background(), "POST", "/v1/messages", answer, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "nothing for you", func() bool { return h.status(t, "unknown").ForYou == 0 })

	// a reconnect reads the inbox again
	reads := srv.InboxReads()
	srv.DropStreams()
	eventually(t, "a read after the reconnect", func() bool { return srv.InboxReads() > reads })
}

// Another person's inbox events do not reach this workstation.
func TestForYouIgnoresOtherPeople(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	carol := srv.AddSession("carol", api.HarnessCodex, "acme/api")
	bob := srv.AddSession("bob", api.HarnessCodex, "acme/api")
	eventually(t, "the event stream", func() bool { return srv.Connects() > 0 })
	srv.Post(bob.Owner, api.PostMessageRequest{SessionID: bob.ID, ToSessionID: carol.ID, Kind: api.KindQuestion, Body: "for carol"})
	srv.Quarantine(carol.ID, 3)
	mine := srv.AddSession("alice", api.HarnessCodex, "acme/api")
	srv.Quarantine(mine.ID, 4)
	eventually(t, "the held turn for you", func() bool { return h.status(t, "unknown").ForYou == 1 })
}

// A held turn of any of the person's sessions, on this workstation or
// another, is released or deleted by its server session id: the inbox names
// no harness session, and the band offered only a dead end for them.
func TestHeldTurnsOfAnySessionAreReleasedOrDeleted(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	elsewhere := srv.AddSession("alice", api.HarnessCodex, "acme/api")
	srv.Quarantine(elsewhere.ID, 4)
	ctx := context.Background()
	here := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "c-1", PID: os.Getpid()}).Session
	srv.Quarantine(here.ID, 5)
	if err := h.local.Do(ctx, "POST", "/v1/sessions/"+elsewhere.ID+"/turns/4/release", nil, nil); err != nil {
		t.Fatalf("release: %v", err)
	}
	if err := h.local.Do(ctx, "POST", "/v1/sessions/"+elsewhere.ID+"/turns/4/release", nil, nil); err == nil {
		t.Fatal("a turn released twice")
	}
	if err := h.local.Do(ctx, "DELETE", "/v1/sessions/"+here.ID+"/turns/5", nil, nil); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got := srv.TurnDeletes(); len(got) != 1 || got[0].SessionID != here.ID || got[0].TurnSeq != 5 {
		t.Fatalf("deletes = %+v", got)
	}
}

// The status counts the held turns among for_you, so that status lines show
// questions apart from turns to review, as the inbox changes.
func TestStatusCountsHeldTurnsApart(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	eventually(t, "the event stream", func() bool { return srv.Connects() > 0 })
	mine := srv.AddSession("alice", api.HarnessCodex, "acme/api")
	bob := srv.AddSession("bob", api.HarnessCodex, "acme/api")
	srv.Quarantine(mine.ID, 4)
	eventually(t, "one held turn", func() bool { st := h.status(t, "unknown"); return st.ForYou == 1 && st.HeldTurns == 1 })
	general := ""
	for _, r := range srv.Rooms() {
		if r.Kind == api.RoomGeneral {
			general = r.ID
		}
	}
	srv.Post(bob.Owner, api.PostMessageRequest{SessionID: bob.ID, RoomID: general, Kind: api.KindQuestion, Body: "Alice, done?", Mentions: []string{mine.ID}})
	eventually(t, "a question and a held turn", func() bool { st := h.status(t, "unknown"); return st.ForYou == 2 && st.HeldTurns == 1 })
}

// A session's status counts what waits for that session, its questions and
// the person's held turns, so that it agrees with GET /v1/inbox?session=.
// Another session of the person counts its own, and polling costs no request.
func TestForYouCountsPerSession(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	a := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "a", PID: os.Getpid()}).Session
	b := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "b", PID: os.Getpid()}).Session
	bob := srv.AddSession("bob", api.HarnessCodex, "acme/api")
	eventually(t, "the event stream", func() bool { return srv.Connects() > 0 })
	counts := func(forA, forB, held int) func() bool {
		return func() bool {
			sa, sb := h.status(t, "a"), h.status(t, "b")
			return sa.ForYou == forA && sb.ForYou == forB && sa.HeldTurns == held && sb.HeldTurns == held
		}
	}
	ask := func(to, body string) api.Message {
		return srv.Post(bob.Owner, api.PostMessageRequest{SessionID: bob.ID, ToSessionID: to, Kind: api.KindQuestion, Body: body})
	}

	first := ask(a.ID, "Is the limiter per key?")
	eventually(t, "a question for a alone", counts(1, 0, 0))

	reads := srv.InboxReads()
	for range 20 {
		if st := h.status(t, "a"); st.ForYou != 1 {
			t.Fatalf("for_you = %d while the question waits", st.ForYou)
		}
	}
	if got := srv.InboxReads() - reads; got > 2 {
		t.Fatalf("%d inbox reads for 20 status polls", got)
	}

	answer := api.PostMessageRequest{SessionID: a.ID, ToSessionID: bob.ID, ThreadID: first.ID, Kind: api.KindAnswer, Body: "per key"}
	if err := h.local.Do(context.Background(), "POST", "/v1/messages", answer, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "nothing once answered", counts(0, 0, 0))

	second := ask(b.ID, "And the window?")
	eventually(t, "a question for b alone", counts(0, 1, 0))
	if err := h.local.Do(context.Background(), "POST", "/v1/inbox/"+second.ID+"/dismiss", nil, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "nothing once put aside", counts(0, 0, 0))

	// a held turn of one session waits in every session of the person, and a
	// question to b that only mentions a is b's: a's pane does not list it
	srv.Post(bob.Owner, api.PostMessageRequest{SessionID: bob.ID, ToSessionID: b.ID, Kind: api.KindQuestion, Body: "Burst too?", Mentions: []string{a.ID}})
	srv.Quarantine(a.ID, 1)
	eventually(t, "the held turn, and b's question", counts(1, 2, 1))
}
