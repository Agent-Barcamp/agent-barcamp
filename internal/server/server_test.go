package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

func roomKeys(rooms []api.Room) []string {
	var out []string
	for _, r := range rooms {
		out = append(out, string(r.Kind)+":"+r.Key)
	}
	slices.Sort(out)
	return out
}

func TestEnrolment(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	oidc := r.client(t, "oidc:alice")
	var res api.EnrolWorkstationResponse
	oidc.must(http.StatusOK, "POST", "/api/v1/workstations", api.EnrolWorkstationRequest{Name: "laptop"}, &res)
	if res.WorkstationID == "" || len(res.Credential) != 43 {
		t.Fatalf("enrolment %+v", res)
	}
	ws := r.client(t, res.Credential)
	var list []api.Workstation
	ws.must(http.StatusOK, "GET", "/api/v1/workstations", nil, &list)
	if len(list) != 1 || list[0].Name != "laptop" || list[0].ID != res.WorkstationID {
		t.Fatalf("list %+v", list)
	}

	var e api.Error
	if got := oidc.do("POST", "/api/v1/workstations", api.EnrolWorkstationRequest{Name: "laptop"}, &e); got != http.StatusConflict || e.Code != "name_taken" {
		t.Fatalf("duplicate name: %d %+v", got, e)
	}
	var res2 api.EnrolWorkstationResponse
	oidc.must(http.StatusOK, "POST", "/api/v1/workstations", api.EnrolWorkstationRequest{Name: "laptop", Replace: true}, &res2)
	ws.must(http.StatusUnauthorized, "GET", "/api/v1/workstations", nil, nil)
	ws2 := r.client(t, res2.Credential)

	r.client(t, "oidc-garbage").must(http.StatusUnauthorized, "POST", "/api/v1/workstations", api.EnrolWorkstationRequest{Name: "x"}, nil)
	r.client(t, "").must(http.StatusUnauthorized, "POST", "/api/v1/workstations", api.EnrolWorkstationRequest{Name: "x"}, nil)
	oidc.must(http.StatusBadRequest, "POST", "/api/v1/workstations", api.EnrolWorkstationRequest{Name: " "}, nil)

	// Only the person or an administrator revokes.
	bob := r.client(t, "dev:bob")
	bob.must(http.StatusForbidden, "DELETE", "/api/v1/workstations/"+res2.WorkstationID, nil, nil)
	r.client(t, "dev:root:admins").must(http.StatusNoContent, "DELETE", "/api/v1/workstations/"+res2.WorkstationID, nil, nil)
	ws2.must(http.StatusUnauthorized, "GET", "/api/v1/workstations", nil, nil)
	bob.must(http.StatusNotFound, "DELETE", "/api/v1/workstations/not-a-uuid", nil, nil)
}

func TestDevAuthOffRefusesDevTokens(t *testing.T) {
	r := newCluster(t, 1, func(c *Config) { c.DevAuth = false })[0]
	r.client(t, "dev:alice").must(http.StatusUnauthorized, "GET", "/api/v1/rooms", nil, nil)
	r.client(t, "dev:alice").must(http.StatusUnauthorized, "POST", "/api/v1/workstations", api.EnrolWorkstationRequest{Name: "x"}, nil)
	r.client(t, "a.b.c").must(http.StatusUnauthorized, "GET", "/api/v1/rooms", nil, nil)
}

func TestSessionsAutoJoin(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	res := alice.register("h1", "acme/api", "feat/PROJ-7-thing")
	if api.AttributeValue(res.Session.Attributes, "ticket") != "PROJ-7" || res.Session.Owner.Person != "alice" {
		t.Fatalf("session %+v", res.Session)
	}
	if got := roomKeys(res.Rooms); !slices.Equal(got, []string{"repo:acme/api", "task:PROJ-7"}) {
		t.Fatalf("rooms %v", got)
	}
	for _, room := range res.Rooms {
		if room.Online != 1 {
			t.Errorf("room %s online %d", room.Key, room.Online)
		}
	}

	op := r.client(t, "dev:olga:ops")
	opRes := op.register("h2", "secret/vault", "main")
	if got := roomKeys(opRes.Rooms); !slices.Equal(got, []string{"general:general"}) {
		t.Fatalf("operator rooms %v", got)
	}

	// Heartbeat, state change and a new ticket with its room.
	busy := api.StateBusy
	attrs := []api.Attribute{{Name: "branch", Value: "feat/PROJ-8"}, {Name: "ticket", Value: "PROJ-8"}}
	var sess api.Session
	alice.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+res.Session.ID, api.UpdateSessionRequest{State: &busy, Attributes: &attrs,
		AutoJoin: []api.RoomRef{{Kind: api.RoomRepo, Key: "acme/api"}, {Kind: api.RoomTask, Key: "PROJ-8"}}}, &sess)
	if sess.State != busy || api.AttributeValue(sess.Attributes, "ticket") != "PROJ-8" {
		t.Fatalf("patched %+v", sess)
	}
	var rooms []api.Room
	alice.must(http.StatusOK, "GET", "/api/v1/rooms", nil, &rooms)
	if got := roomKeys(rooms); !slices.Equal(got, []string{"repo:acme/api", "task:PROJ-7", "task:PROJ-8"}) {
		t.Fatalf("alice's readable rooms %v", got)
	}
	bad := api.SessionState("sleepy")
	alice.must(http.StatusBadRequest, "PATCH", "/api/v1/sessions/"+res.Session.ID, api.UpdateSessionRequest{State: &bad}, nil)

	// Reading sessions follows the repository.
	alice.must(http.StatusOK, "GET", "/api/v1/sessions/"+res.Session.ID, nil, &sess)
	r.client(t, "dev:bob:acme-devs").must(http.StatusOK, "GET", "/api/v1/sessions/"+res.Session.ID, nil, nil)
	r.client(t, "dev:eve").must(http.StatusNotFound, "GET", "/api/v1/sessions/"+res.Session.ID, nil, nil)
	r.client(t, "dev:eve").must(http.StatusForbidden, "PATCH", "/api/v1/sessions/"+res.Session.ID, api.UpdateSessionRequest{}, nil)
	op.must(http.StatusOK, "GET", "/api/v1/sessions/"+res.Session.ID, nil, nil)

	alice.must(http.StatusOK, "POST", "/api/v1/sessions/"+res.Session.ID+"/end", nil, &sess)
	if sess.State != api.StateEnded || sess.EndedAt == nil {
		t.Fatalf("ended %+v", sess)
	}
	alice.must(http.StatusConflict, "POST", "/api/v1/rooms/join", api.JoinRoomRequest{SessionID: sess.ID, Kind: api.RoomRepo, Key: "acme/web"}, nil)

	// Registering again revives the session.
	again := alice.register("h1", "acme/api", "")
	if again.Session.ID != res.Session.ID || again.Session.State != api.StateIdle {
		t.Fatalf("revived %+v", again.Session)
	}
	alice.must(http.StatusBadRequest, "POST", "/api/v1/sessions", api.RegisterSessionRequest{Harness: api.HarnessCodex}, nil)
}

func TestJoinRules(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	sess := alice.register("h1", "acme/api", "feat/PROJ-1").Session
	join := func(kind api.RoomKind, key string) (int, api.Error, api.Room) {
		var room api.Room
		code := alice.do("POST", "/api/v1/rooms/join", api.JoinRoomRequest{SessionID: sess.ID, Kind: kind, Key: key}, &room)
		return code, alice.lastErr, room
	}
	if code, _, _ := join(api.RoomRepo, "secret/vault"); code != http.StatusForbidden {
		t.Errorf("unreadable repo: %d", code)
	}
	if code, _, _ := join(api.RoomRepo, "nobody/knows"); code != http.StatusNotFound {
		t.Errorf("unknown repo: %d", code)
	}
	if code, _, _ := join(api.RoomTask, "not a key"); code != http.StatusNotFound {
		t.Errorf("unknown ticket: %d", code)
	}
	if code, _, _ := join(api.RoomGeneral, "general"); code != http.StatusForbidden {
		t.Errorf("general by join outside the operators group: %d", code)
	}
	if code, _, _ := join(api.RoomDirect, "x"); code != http.StatusBadRequest {
		t.Errorf("direct by join: %d", code)
	}
	code, _, room := join(api.RoomRepo, "acme/web")
	if code != http.StatusOK || room.Kind != api.RoomRepo || room.Key != "acme/web" || room.Online != 1 {
		t.Fatalf("join acme/web: %d %+v", code, room)
	}
	if code, e, _ := join(api.RoomTask, "PROJ-2"); code != http.StatusTooManyRequests || e.Code != "room_limit" {
		t.Errorf("past the limit: %d %+v", code, e)
	}
	if code, _, _ := join(api.RoomRepo, "acme/web"); code != http.StatusOK {
		t.Errorf("rejoin within the limit: %d", code)
	}
	alice.must(http.StatusNoContent, "POST", "/api/v1/rooms/"+room.ID+"/leave", api.LeaveRoomRequest{SessionID: sess.ID}, nil)
	alice.must(http.StatusNotFound, "POST", "/api/v1/rooms/"+room.ID+"/leave", api.LeaveRoomRequest{SessionID: sess.ID}, nil)
	if code, _, _ := join(api.RoomTask, "PROJ-2"); code != http.StatusOK {
		t.Errorf("join after leaving: %d", code)
	}

	// A task room is readable through its linked repositories.
	carol := r.client(t, "dev:carol")
	csess := carol.register("hc", "", "").Session
	carol.must(http.StatusForbidden, "POST", "/api/v1/rooms/join", api.JoinRoomRequest{SessionID: csess.ID, Kind: api.RoomTask, Key: "PROJ-1"}, nil)
	var bobRooms []api.Room
	r.client(t, "dev:bob:acme-devs").must(http.StatusOK, "GET", "/api/v1/rooms", nil, &bobRooms)
	if !slices.Contains(roomKeys(bobRooms), "task:PROJ-1") {
		t.Errorf("bob cannot see PROJ-1: %v", roomKeys(bobRooms))
	}
}

func TestMessagesDeletionAndIdempotency(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	bob := r.client(t, "dev:bob:acme-devs")
	sa := alice.register("ha", "acme/api", "")
	sb := bob.register("hb", "acme/api", "")
	room := sa.Rooms[0]

	m := alice.post(api.PostMessageRequest{SessionID: sa.Session.ID, RoomID: room.ID, Kind: api.KindNote, Body: "hi"}, "Idempotency-Key", "k1")
	if m.Author.SessionID != sa.Session.ID || m.Author.Person != "alice" || m.ExpiresAt.Before(time.Now().Add(89*24*time.Hour)) {
		t.Fatalf("message %+v", m)
	}
	again := alice.post(api.PostMessageRequest{SessionID: sa.Session.ID, RoomID: room.ID, Kind: api.KindNote, Body: "hi"}, "Idempotency-Key", "k1")
	if again.ID != m.ID {
		t.Fatal("idempotency key ignored")
	}
	reply := bob.post(api.PostMessageRequest{SessionID: sb.Session.ID, RoomID: room.ID, Kind: api.KindAnswer, Body: "yo", ThreadID: m.ID})
	var msgs []api.Message
	bob.must(http.StatusOK, "GET", "/api/v1/rooms/"+room.ID+"/messages?limit=1", nil, &msgs)
	if len(msgs) != 1 || msgs[0].ID != reply.ID || msgs[0].ThreadID != m.ID {
		t.Fatalf("newest page %+v", msgs)
	}
	bob.must(http.StatusOK, "GET", "/api/v1/rooms/"+room.ID+"/messages?before="+strconv.FormatInt(reply.Seq, 10), nil, &msgs)
	if len(msgs) != 1 || msgs[0].ID != m.ID {
		t.Fatalf("older page %+v", msgs)
	}
	var presence []api.Presence
	bob.must(http.StatusOK, "GET", "/api/v1/rooms/"+room.ID+"/presence", nil, &presence)
	if len(presence) != 2 {
		t.Fatalf("presence %+v", presence)
	}

	eve := r.client(t, "dev:eve")
	eve.must(http.StatusForbidden, "GET", "/api/v1/rooms/"+room.ID+"/messages", nil, nil)
	eve.must(http.StatusForbidden, "POST", "/api/v1/messages", api.PostMessageRequest{SessionID: eve.registerWorkingOn("e", "", "test").Session.ID, RoomID: room.ID, Kind: api.KindNote, Body: "x"}, nil)
	alice.must(http.StatusBadRequest, "POST", "/api/v1/messages", api.PostMessageRequest{RoomID: room.ID, Kind: "shout", Body: "x"}, nil)
	alice.must(http.StatusBadRequest, "POST", "/api/v1/messages", api.PostMessageRequest{RoomID: room.ID, ToSessionID: sb.Session.ID, Kind: api.KindNote, Body: "x"}, nil)
	alice.must(http.StatusBadRequest, "POST", "/api/v1/messages", api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: " "}, nil)
	alice.must(http.StatusBadRequest, "POST", "/api/v1/messages", api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "x", ThreadID: "nope"}, nil)
	alice.must(http.StatusForbidden, "POST", "/api/v1/messages", api.PostMessageRequest{SessionID: sb.Session.ID, RoomID: room.ID, Kind: api.KindNote, Body: "x"}, nil)
	alice.must(http.StatusBadRequest, "GET", "/api/v1/rooms/"+room.ID+"/messages?limit=0", nil, nil)

	// Deletion: not by others, by the author, and by administrators.
	bob.must(http.StatusForbidden, "DELETE", "/api/v1/messages/"+m.ID, nil, nil)
	alice.must(http.StatusNoContent, "DELETE", "/api/v1/messages/"+m.ID, nil, nil)
	alice.must(http.StatusNotFound, "DELETE", "/api/v1/messages/"+m.ID, nil, nil)
	r.client(t, "dev:root:admins").must(http.StatusNoContent, "DELETE", "/api/v1/messages/"+reply.ID, nil, nil)
	bob.must(http.StatusOK, "GET", "/api/v1/rooms/"+room.ID+"/messages", nil, &msgs)
	if len(msgs) != 0 {
		t.Fatalf("deleted messages listed %+v", msgs)
	}

	// Direct messages need read access to the target session.
	eve.must(http.StatusNotFound, "POST", "/api/v1/messages", api.PostMessageRequest{SessionID: eve.registerWorkingOn("e", "", "test").Session.ID, ToSessionID: sb.Session.ID, Kind: api.KindNote, Body: "x"}, nil)
	dm := alice.post(api.PostMessageRequest{SessionID: sa.Session.ID, ToSessionID: sb.Session.ID, Kind: api.KindNote, Body: "psst"})
	dm2 := bob.post(api.PostMessageRequest{SessionID: sb.Session.ID, ToSessionID: sa.Session.ID, Kind: api.KindNote, Body: "ok"})
	if dm.RoomID != dm2.RoomID || dm.RoomID == room.ID {
		t.Fatalf("direct rooms differ: %s %s", dm.RoomID, dm2.RoomID)
	}
	if dm.ExpiresAt.After(time.Now().Add(31 * 24 * time.Hour)) {
		t.Fatalf("direct message expiry %v", dm.ExpiresAt)
	}
	r.client(t, "dev:carl:acme-devs").must(http.StatusForbidden, "GET", "/api/v1/rooms/"+dm.RoomID+"/messages", nil, nil)
	alice.must(http.StatusBadRequest, "POST", "/api/v1/messages", api.PostMessageRequest{SessionID: sa.Session.ID, ToSessionID: sa.Session.ID, Kind: api.KindNote, Body: "me"}, nil)
}

func TestUrgencies(t *testing.T) {
	sess := func(id string) store.Session {
		var s store.Session
		s.ID = id
		return s
	}
	members := []store.Session{sess("author"), sess("a"), sess("b")}
	repo := store.Room{Room: api.Room{Kind: api.RoomRepo}}
	direct := store.Room{Room: api.Room{Kind: api.RoomDirect}}
	msg := func(kind api.MessageKind, to string, mentions ...string) store.Message {
		var m store.Message
		m.Kind, m.ToSessionID, m.Mentions, m.Author.SessionID = kind, to, mentions, "author"
		return m
	}
	cases := []struct {
		name string
		room store.Room
		msg  store.Message
		want []api.Delivery
	}{
		{"note", repo, msg(api.KindNote, ""), nil},
		{"question to nobody", repo, msg(api.KindQuestion, ""), nil},
		{"warning", repo, msg(api.KindWarning, ""), []api.Delivery{{SessionID: "a", Urgency: api.UrgencyBoundary, Reason: api.ReasonWarning}, {SessionID: "b", Urgency: api.UrgencyBoundary, Reason: api.ReasonWarning}}},
		{"mention", repo, msg(api.KindNote, "", "b"), []api.Delivery{{SessionID: "b", Urgency: api.UrgencyWake, Reason: api.ReasonMention}}},
		{"warning with mention", repo, msg(api.KindWarning, "", "a"), []api.Delivery{{SessionID: "a", Urgency: api.UrgencyWake, Reason: api.ReasonMention}, {SessionID: "b", Urgency: api.UrgencyBoundary, Reason: api.ReasonWarning}}},
		{"question to a", repo, msg(api.KindQuestion, "a"), []api.Delivery{{SessionID: "a", Urgency: api.UrgencyWake, Reason: api.ReasonQuestion}}},
		{"note to a", repo, msg(api.KindNote, "a"), nil},
		{"direct note", direct, msg(api.KindNote, "a"), []api.Delivery{{SessionID: "a", Urgency: api.UrgencyWake, Reason: api.ReasonDirect}, {SessionID: "b", Urgency: api.UrgencyWake, Reason: api.ReasonDirect}}},
		{"direct question", direct, msg(api.KindQuestion, ""), []api.Delivery{{SessionID: "a", Urgency: api.UrgencyWake, Reason: api.ReasonQuestion}, {SessionID: "b", Urgency: api.UrgencyWake, Reason: api.ReasonQuestion}}},
	}
	for _, c := range cases {
		if got := urgencies(c.room, members, c.msg); !slices.Equal(got, c.want) {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

// TestEndToEnd runs two replicas on one database: a post on one arrives over
// the event stream of the other, a reconnect replays what was missed and
// re-sends unacknowledged wake deliveries, and a deletion is retracted.
func TestEndToEnd(t *testing.T) {
	replicas := newCluster(t, 2, nil)
	a, b := replicas[0], replicas[1]
	alice := a.client(t, "dev:alice:acme-devs").enrol("alice-laptop")
	bob := b.client(t, "dev:bob:acme-devs").enrol("bob-laptop")
	sa := alice.register("ha", "acme/api", "feat/PROJ-5")
	sb := bob.register("hb", "acme/api", "")
	room := sa.Rooms[0]
	if room.Kind != api.RoomRepo {
		room = sa.Rooms[1]
	}

	st, _, _ := bob.stream("")
	m1 := alice.post(api.PostMessageRequest{SessionID: sa.Session.ID, RoomID: room.ID, Kind: api.KindQuestion,
		Body: "who changed the schema?", Mentions: []string{sb.Session.ID}})
	ev := st.next(api.EventMessageCreated)
	if !ev.HasID || ev.ID != strconv.FormatInt(ev.Event.Seq, 10) || ev.Event.Message.ID != m1.ID {
		t.Fatalf("live event %+v", ev)
	}
	if !slices.Equal(ev.Event.Deliveries, []api.Delivery{{SessionID: sb.Session.ID, Urgency: api.UrgencyWake, Reason: api.ReasonMention}}) {
		t.Fatalf("deliveries %+v", ev.Event.Deliveries)
	}
	lastID := ev.ID

	// A warning posted while bob is away arrives on reconnect, and the
	// unacknowledged wake for m1 is re-sent without an id.
	st.close()
	m2 := alice.post(api.PostMessageRequest{SessionID: sa.Session.ID, RoomID: room.ID, Kind: api.KindWarning, Body: "migrating now"})
	st2, _, _ := bob.stream(lastID)
	resent := st2.next(api.EventMessageCreated)
	if resent.HasID || resent.Event.Message.ID != m1.ID {
		t.Fatalf("re-sent wake %+v", resent)
	}
	replayed := st2.next(api.EventMessageCreated)
	if !replayed.HasID || replayed.Event.Message.ID != m2.ID ||
		!slices.Equal(replayed.Event.Deliveries, []api.Delivery{{SessionID: sb.Session.ID, Urgency: api.UrgencyBoundary, Reason: api.ReasonWarning}}) {
		t.Fatalf("replayed %+v", replayed)
	}

	// Once acknowledged, the wake is not re-sent.
	bob.must(http.StatusNoContent, "POST", "/api/v1/deliveries", api.AckDeliveryRequest{MessageID: m1.ID, SessionID: sb.Session.ID}, nil)
	bob.must(http.StatusNoContent, "POST", "/api/v1/deliveries", api.AckDeliveryRequest{MessageID: m1.ID, SessionID: sb.Session.ID}, nil)
	bob.must(http.StatusNotFound, "POST", "/api/v1/deliveries", api.AckDeliveryRequest{MessageID: sa.Session.ID, SessionID: sb.Session.ID}, nil)
	bob.must(http.StatusForbidden, "POST", "/api/v1/deliveries", api.AckDeliveryRequest{MessageID: m1.ID, SessionID: sa.Session.ID}, nil)
	st2.close()
	st3, _, _ := bob.stream(replayed.ID)
	st3.none(api.EventMessageCreated, 300*time.Millisecond)

	// Retraction reaches the other replica.
	alice.must(http.StatusNoContent, "DELETE", "/api/v1/messages/"+m1.ID, nil, nil)
	ret := st3.next(api.EventMessageRetracted)
	if ret.Event.MessageID != m1.ID || ret.Event.RoomID != room.ID {
		t.Fatalf("retraction %+v", ret)
	}
	select {
	case <-st3.keepAlives:
	case <-time.After(2 * time.Second):
		t.Fatal("no keep-alive comment")
	}

	// A replay from before the deletion no longer carries the message.
	st3.close()
	st4, _, _ := bob.stream(lastID)
	for {
		ev := st4.next(api.EventMessageRetracted)
		if ev.Event.MessageID == m1.ID {
			break
		}
	}
}

func TestCursorExpired(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	sa := alice.register("ha", "acme/api", "")
	alice.fixturePost(api.PostMessageRequest{RoomID: sa.Rooms[0].ID, Kind: api.KindNote, Body: "x"})
	if _, err := r.pool.Exec(context.Background(), `UPDATE events SET at = now() - interval '25 hours'`); err != nil {
		t.Fatal(err)
	}
	_, code, e := alice.stream("1")
	if code != http.StatusGone || e.Code != "cursor_expired" {
		t.Fatalf("got %d %+v", code, e)
	}
	_, code, _ = alice.stream("x")
	if code != http.StatusBadRequest {
		t.Fatalf("bad cursor: %d", code)
	}
}

func TestMaintenanceClosesIdleTaskRooms(t *testing.T) {
	r := newCluster(t, 1, func(c *Config) { c.TaskIdleClose = time.Nanosecond })[0]
	alice := r.client(t, "dev:alice:acme-devs")
	sa := alice.register("ha", "acme/api", "feat/PROJ-9")
	var task api.Room
	for _, room := range sa.Rooms {
		if room.Kind == api.RoomTask {
			task = room
		}
	}
	st, _, _ := alice.stream("")
	if err := r.srv.Maintain(context.Background()); err != nil {
		t.Fatal(err)
	}
	ev := st.next(api.EventRoomClosed)
	if ev.Event.RoomID != task.ID {
		t.Fatalf("closed %+v", ev)
	}
	var e api.Error
	if code := alice.do("POST", "/api/v1/messages", api.PostMessageRequest{SessionID: sa.Session.ID, RoomID: task.ID, Kind: api.KindNote, Body: "x"}, &e); code != http.StatusConflict || e.Code != "room_closed" {
		t.Fatalf("post to closed room: %d %+v", code, e)
	}
	// Joining again reopens it while the ticket is not done.
	var room api.Room
	alice.must(http.StatusOK, "POST", "/api/v1/rooms/join", api.JoinRoomRequest{SessionID: sa.Session.ID, Kind: api.RoomTask, Key: "PROJ-9"}, &room)
	if room.ClosedAt != nil {
		t.Fatalf("not reopened %+v", room)
	}
}

func TestHealthMetricsAndRouting(t *testing.T) {
	r := newCluster(t, 1, func(c *Config) {
		c.OIDCIssuer, c.OIDCClientID, c.OIDCScopes = "https://idp.example.org", "agent-barcamp-cli", "openid groups"
	})[0]
	c := r.client(t, "")
	c.must(http.StatusOK, "GET", "/healthz", nil, nil)
	c.must(http.StatusOK, "GET", "/readyz", nil, nil)
	var sc api.ServerConfig
	c.must(http.StatusOK, "GET", "/api/v1/config", nil, &sc)
	if sc.OIDCIssuer != "https://idp.example.org" || sc.OIDCClientID != "agent-barcamp-cli" ||
		!slices.Equal(sc.OIDCScopes, []string{"openid", "groups"}) {
		t.Errorf("config %+v", sc)
	}
	c.must(http.StatusNotFound, "GET", "/api/v1/nothing", nil, nil)
	c.must(http.StatusNotFound, "PUT", "/api/v1/rooms", nil, nil)
	c.must(http.StatusUnauthorized, "GET", "/api/v1/rooms", nil, nil)
	for _, p := range []string{"GET /api/v1/search?q=x", "GET /api/v1/me/access-log", "GET /api/v1/sessions/x/turns",
		"PUT /api/v1/sessions/x/turns/1", "DELETE /api/v1/sessions/x/turns/1", "DELETE /api/v1/sessions/x/transcript"} {
		method, path, _ := strings.Cut(p, " ")
		c.must(http.StatusUnauthorized, method, path, nil, nil)
	}
	alice := r.client(t, "dev:alice:acme-devs")
	sa := alice.register("ha", "acme/api", "")
	alice.fixturePost(api.PostMessageRequest{RoomID: sa.Rooms[0].ID, Kind: api.KindNote, Body: "x"})

	rec := httptest.NewRecorder()
	r.srv.Metrics.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	for _, want := range []string{"barcamp_messages_posted_total 1", `barcamp_http_requests_total{code="200",route="POST /api/v1/messages"} 1`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("metrics lack %q", want)
		}
	}
}
