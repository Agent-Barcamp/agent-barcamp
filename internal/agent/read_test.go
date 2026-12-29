package agent

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
)

// A message a session read through the room's history (messages.read) is
// not delivered to it afterwards; other sessions still get theirs.
func TestReadMessagesAreNotDelivered(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	transcript := filepath.Join(h.dir, "c5.jsonl")
	inbox := newFakeInbox(t, h.dir, transcript)
	reg := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "c5", TranscriptPath: transcript, InboxSocket: inbox.path})
	other := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "c6", TranscriptPath: transcript, InboxSocket: inbox.path})
	room := h.joinRoom(t, reg.Session.ID, api.RoomRepo, "acme/web")
	h.joinRoom(t, other.Session.ID, api.RoomRepo, "acme/web")
	bob := srv.AddSession("bob", api.HarnessClaudeCode, "")
	eventually(t, "the event stream", func() bool { return srv.Connects() > 0 })

	// warnings wait for a turn boundary of an idle session
	w1 := srv.Post(bob.Owner, api.PostMessageRequest{RoomID: room, Kind: api.KindWarning, Body: "renaming column x"})
	w2 := srv.Post(bob.Owner, api.PostMessageRequest{RoomID: room, Kind: api.KindWarning, Body: "renaming column y"})
	queued := func(id, session string) bool {
		h.agent.mu.Lock()
		defer h.agent.mu.Unlock()
		return h.agent.queuedLocked(deliveryKey(id, session, false))
	}
	eventually(t, "both queued for both sessions", func() bool {
		return queued(w1.ID, reg.Session.ID) && queued(w2.ID, reg.Session.ID) && queued(w1.ID, other.Session.ID)
	})
	h.agent.handleEvent(context.Background(), nil, api.Event{Type: api.EventMessagesRead, SessionID: reg.Session.ID, RoomID: room, MessageIDs: []string{w1.ID}})
	if queued(w1.ID, reg.Session.ID) || !queued(w2.ID, reg.Session.ID) || !queued(w1.ID, other.Session.ID) {
		t.Fatal("messages.read dropped the wrong deliveries")
	}
	if err := h.local.Do(context.Background(), "POST", "/v1/sessions/c5/state", api.HelperStateRequest{State: api.StateBusy}, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "w2 delivered", func() bool { return inbox.count(MessageMarker(w2.ID)) >= 1 })
	time.Sleep(50 * time.Millisecond)
	h.agent.mu.Lock()
	_, sent := h.agent.st.Journal[deliveryKey(w1.ID, reg.Session.ID, false)]
	h.agent.mu.Unlock()
	if sent {
		t.Fatal("a read message was delivered")
	}
}

// The helper forwards reads of a thread and of who is online for a scope,
// with their parameters.
func TestThreadAndPresenceAreForwarded(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	reg := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "c7"})
	bob := srv.AddSession("bob", api.HarnessClaudeCode, "acme/api")
	room := h.joinRoom(t, reg.Session.ID, api.RoomRepo, "acme/web")
	q := srv.Post(bob.Owner, api.PostMessageRequest{RoomID: room, Kind: api.KindQuestion, Body: "why?"})
	srv.Post(bob.Owner, api.PostMessageRequest{RoomID: room, ThreadID: q.ID, Kind: api.KindNote, Body: "because"})

	var page api.MessagePage
	if err := h.local.Do(context.Background(), "GET", "/v1/messages/"+q.ID+"/thread?limit=1&harness_session_id=c7", nil, &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 1 || page.Messages[0].Body != "because" || !page.Truncated {
		t.Fatalf("thread %+v", page)
	}
	var online []api.Presence
	if err := h.local.Do(context.Background(), "GET", "/v1/presence?repo=acme/api", nil, &online); err != nil {
		t.Fatal(err)
	}
	if len(online) == 0 || online[0].Session.Repo != "acme/api" {
		t.Fatalf("presence %+v", online)
	}
}

// The fake takes posts without room_id, as the server does: about a scope,
// and as a reply in a thread.
func TestPostsWithoutRoomAreForwarded(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	reg := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "c8"})
	post := func(req api.PostMessageRequest) api.Message {
		t.Helper()
		req.SessionID, req.Body = reg.Session.ID, "x"
		var m api.Message
		if err := h.local.Do(context.Background(), "POST", "/v1/messages", req, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	scope := api.Scope{Kind: api.ScopePath, Repo: "acme/api", Key: "cmd"}
	q := post(api.PostMessageRequest{Kind: api.KindQuestion, Scope: &scope})
	a := post(api.PostMessageRequest{Kind: api.KindAnswer, ThreadID: q.ID})
	if a.RoomID != q.RoomID || a.About == nil || *a.About != scope || a.Scope != nil || a.Direct {
		t.Fatalf("question %+v, answer %+v", q, a)
	}
}
