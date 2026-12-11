package client_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
)

func TestSessionsRoomsMessages(t *testing.T) {
	srv := fake.New(t)
	c := client.New(srv.URL, srv.Enrol("alice", "laptop"))
	ctx := context.Background()

	reg, err := c.RegisterSession(ctx, api.RegisterSessionRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "h1", Repo: "acme/api",
		Attributes: []api.Attribute{{Name: "ticket", Value: "PROJ-1"}},
		AutoJoin:   []api.RoomRef{{Kind: api.RoomRepo, Key: "acme/api"}, {Kind: api.RoomTask, Key: "PROJ-1"}, {Kind: api.RoomGeneral}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Rooms) != 3 {
		t.Fatalf("rooms = %+v, want repo, task and general", reg.Rooms)
	}
	busy := api.StateBusy
	if s, err := c.UpdateSession(ctx, reg.Session.ID, api.UpdateSessionRequest{State: &busy}); err != nil || s.State != api.StateBusy {
		t.Fatalf("update = %+v, %v", s, err)
	}
	m, err := c.PostMessage(ctx, api.PostMessageRequest{SessionID: reg.Session.ID, RoomID: reg.Rooms[0].ID, Kind: api.KindNote, Body: "hi"}, "k1")
	if err != nil {
		t.Fatal(err)
	}
	again, err := c.PostMessage(ctx, api.PostMessageRequest{SessionID: reg.Session.ID, RoomID: reg.Rooms[0].ID, Kind: api.KindNote, Body: "hi"}, "k1")
	if err != nil || again.ID != m.ID {
		t.Fatalf("idempotent repost = %v, %v; want %s", again.ID, err, m.ID)
	}
	msgs, err := c.Messages(ctx, reg.Rooms[0].ID, 0, 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("messages = %+v, %v", msgs, err)
	}
	if err := c.DeleteMessage(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.JoinRoom(ctx, api.JoinRoomRequest{SessionID: reg.Session.ID, Kind: api.RoomRepo, Key: "forbidden/x"}); client.StatusOf(err) != 403 || client.CodeOf(err) != "forbidden" {
		t.Fatalf("join forbidden = %v", err)
	}
	if _, err := c.EndSession(ctx, reg.Session.ID); err != nil {
		t.Fatal(err)
	}
}

func TestErrorWithoutBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	defer srv.Close()
	_, err := client.New(srv.URL, "x").Rooms(context.Background())
	if client.StatusOf(err) != 502 || client.CodeOf(err) != "bad_gateway" {
		t.Fatalf("err = %v", err)
	}
}

type collector struct {
	mu     sync.Mutex
	events []api.Event
	ch     chan api.Event
}

func newCollector() *collector { return &collector{ch: make(chan api.Event, 100)} }

func (c *collector) on(ev api.Event) error {
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
	c.ch <- ev
	return nil
}

func (c *collector) next(t *testing.T) api.Event {
	t.Helper()
	select {
	case ev := <-c.ch:
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("no event within 5 s")
		return api.Event{}
	}
}

func TestStreamResumesWithLastEventID(t *testing.T) {
	srv := fake.New(t)
	c := client.New(srv.URL, srv.Enrol("alice", "laptop"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reg, err := c.RegisterSession(ctx, api.RegisterSessionRequest{Harness: api.HarnessCodex, HarnessSessionID: "h1", Repo: "acme/api"})
	if err != nil {
		t.Fatal(err)
	}
	other := srv.AddSession("bob", api.HarnessClaudeCode, "acme/api")
	col := newCollector()
	done := make(chan error, 1)
	go func() {
		done <- c.Stream(ctx, client.StreamOptions{OnEvent: col.on, MinBackoff: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond})
	}()

	// a direct note wakes as a question does, without an inbox.changed event
	m1 := srv.Post(other.Owner, api.PostMessageRequest{SessionID: other.ID, ToSessionID: reg.Session.ID, Kind: api.KindNote, Body: "one"})
	ev := col.next(t)
	if ev.Message == nil || ev.Message.ID != m1.ID || len(ev.Deliveries) != 1 || ev.Deliveries[0].Urgency != api.UrgencyWake {
		t.Fatalf("event = %+v", ev)
	}
	if err := c.AckDelivery(ctx, m1.ID, reg.Session.ID); err != nil {
		t.Fatal(err)
	}
	srv.DropStreams()
	m2 := srv.Post(other.Owner, api.PostMessageRequest{SessionID: other.ID, RoomID: m1.RoomID, Kind: api.KindNote, Body: "two"})
	if ev := col.next(t); ev.Message == nil || ev.Message.ID != m2.ID {
		t.Fatalf("after reconnect got %+v, want %s", ev, m2.ID)
	}
	ids := srv.LastEventIDs()
	if len(ids) < 2 || ids[len(ids)-1] != fmt.Sprint(m1.Seq) {
		t.Fatalf("Last-Event-ID headers = %v, want the last one %d", ids, m1.Seq)
	}
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatalf("Stream returned %v", err)
	}
}

func TestStreamResyncsAfter410(t *testing.T) {
	srv := fake.New(t)
	c := client.New(srv.URL, srv.Enrol("alice", "laptop"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv.ExpireCursors(100)
	resynced := make(chan struct{}, 1)
	connected := make(chan bool, 10)
	go func() {
		_ = c.Stream(ctx, client.StreamOptions{
			LastEventID: 5,
			OnResync:    func() { resynced <- struct{}{} },
			OnConnected: func(v bool) { connected <- v },
			MinBackoff:  10 * time.Millisecond,
		})
	}()
	select {
	case <-resynced:
	case <-time.After(5 * time.Second):
		t.Fatal("no resync")
	}
	select {
	case v := <-connected:
		if !v {
			t.Fatal("first connection report was false")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not connect after resync")
	}
	if ids := srv.LastEventIDs(); ids[0] != "5" || ids[len(ids)-1] != "" {
		t.Fatalf("Last-Event-ID headers = %q", ids)
	}
}

func TestStreamKeepAliveTimeoutReconnects(t *testing.T) {
	var mu sync.Mutex
	connects := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		connects++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-r.Context().Done() // silent: no keep-alive
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		_ = client.New(srv.URL, "x").Stream(ctx, client.StreamOptions{KeepAlive: 100 * time.Millisecond, MinBackoff: 10 * time.Millisecond, MaxBackoff: 10 * time.Millisecond})
	}()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := connects
		mu.Unlock()
		if n >= 3 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("a silent stream was not dropped and reconnected")
}

// TestFakeThreadsAndInbox checks that the fake follows the real server's
// thread and inbox rules: a reply to a reply joins the root's thread, an
// answer there wakes the asking session, questions to a session reach its
// person after the escalation delay, and a dismissal can be undone.
func TestFakeThreadsAndInbox(t *testing.T) {
	srv := fake.New(t)
	c := client.New(srv.URL, srv.Enrol("alice", "laptop"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reg, err := c.RegisterSession(ctx, api.RegisterSessionRequest{Harness: api.HarnessCodex, HarnessSessionID: "h1", Repo: "acme/api",
		AutoJoin: []api.RoomRef{{Kind: api.RoomRepo, Key: "acme/api"}}})
	if err != nil {
		t.Fatal(err)
	}
	a, room := reg.Session.ID, reg.Rooms[0].ID
	bob := srv.AddSession("bob", api.HarnessClaudeCode, "acme/api")
	col := newCollector()
	go func() { _ = c.Stream(ctx, client.StreamOptions{OnEvent: col.on, MinBackoff: 10 * time.Millisecond}) }()

	q, err := c.PostMessage(ctx, api.PostMessageRequest{SessionID: a, RoomID: room, Kind: api.KindQuestion, Body: "who?"}, "")
	if err != nil {
		t.Fatal(err)
	}
	reply := srv.Post(bob.Owner, api.PostMessageRequest{SessionID: bob.ID, RoomID: room, ThreadID: q.ID, Kind: api.KindNote, Body: "hm"})
	answer := srv.Post(bob.Owner, api.PostMessageRequest{SessionID: bob.ID, RoomID: room, ThreadID: reply.ID, Kind: api.KindAnswer, Body: "me"})
	if answer.ThreadID != q.ID {
		t.Fatalf("answer thread %s, want %s", answer.ThreadID, q.ID)
	}
	for {
		ev := col.next(t)
		if ev.Message == nil || ev.Message.ID != answer.ID {
			continue
		}
		if len(ev.Deliveries) != 1 || ev.Deliveries[0] != (api.Delivery{SessionID: a, Urgency: api.UrgencyWake}) {
			t.Fatalf("answer deliveries %+v", ev.Deliveries)
		}
		break
	}

	srv.SetEscalateAfter(time.Hour)
	ask := srv.Post(bob.Owner, api.PostMessageRequest{SessionID: bob.ID, RoomID: room, Kind: api.KindQuestion, Body: "limits?", Mentions: []string{a}})
	var in api.Inbox
	if err := c.Do(ctx, http.MethodGet, "/api/v1/me/inbox", nil, &in, nil); err != nil || len(in.Items) != 0 {
		t.Fatalf("young question to a session: %+v %v", in, err)
	}
	if err := c.Do(ctx, http.MethodGet, "/api/v1/me/inbox?session="+a, nil, &in, nil); err != nil || len(in.Items) != 1 ||
		in.Items[0].Reason != api.ReasonAskedSession {
		t.Fatalf("session inbox: %+v %v", in, err)
	}
	srv.SetEscalateAfter(0)
	if err := c.Do(ctx, http.MethodGet, "/api/v1/me/inbox", nil, &in, nil); err != nil || len(in.Items) != 1 ||
		in.Items[0].Reason != api.ReasonUnanswered {
		t.Fatalf("escalated: %+v %v", in, err)
	}
	if err := c.Do(ctx, http.MethodPost, "/api/v1/me/inbox/"+ask.ID+"/dismiss", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	in = api.Inbox{}
	if err := c.Do(ctx, http.MethodGet, "/api/v1/me/inbox?dismissed=1", nil, &in, nil); err != nil || len(in.Items) != 1 ||
		in.Items[0].DismissedAt == nil {
		t.Fatalf("dismissed: %+v %v", in, err)
	}
	if err := c.Do(ctx, http.MethodPost, "/api/v1/me/inbox/"+ask.ID+"/restore", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	in = api.Inbox{}
	if err := c.Do(ctx, http.MethodGet, "/api/v1/me/inbox", nil, &in, nil); err != nil || len(in.Items) != 1 || in.Items[0].ID != ask.ID {
		t.Fatalf("restored: %+v %v", in, err)
	}
}

func TestStreamStopsOnUnauthorized(t *testing.T) {
	srv := fake.New(t)
	err := client.New(srv.URL, "wrong").Stream(context.Background(), client.StreamOptions{MinBackoff: time.Millisecond})
	if client.StatusOf(err) != 401 {
		t.Fatalf("err = %v", err)
	}
}
