package agent

import (
	"context"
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
	asked := srv.Post(bob.Owner, api.PostMessageRequest{SessionID: bob.ID, RoomID: general, Kind: api.KindQuestion, Body: "Alice, is the migration done?", Mentions: []string{"alice"}})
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

	// answering as the person in the thread clears the question
	answer := api.PostMessageRequest{RoomID: general, Kind: api.KindAnswer, ThreadID: inbox.Items[0].ThreadID, Body: "Yes, since Monday."}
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
