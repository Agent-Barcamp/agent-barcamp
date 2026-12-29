package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
)

// fakeReviewer accepts "svc.<name>.token" for the services it lists and
// answers service_unknown for "svc.unknown.token".
type fakeReviewer map[string]auth.Service

func (f fakeReviewer) Review(_ context.Context, token string) (auth.Identity, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != "svc" {
		return auth.Identity{}, auth.ErrUnauthenticated
	}
	svc, ok := f[parts[1]]
	if !ok {
		return auth.Identity{}, auth.ErrServiceUnknown
	}
	return auth.Identity{Person: auth.TeamPrefix + svc.Team, DisplayName: svc.Name, Service: &svc}, nil
}

func serviceCluster(t *testing.T) *replica {
	t.Helper()
	r := newCluster(t, 1, nil)[0]
	r.srv.ServiceAccounts = fakeReviewer{
		"helper": {Name: "helper", Team: "platform",
			Rooms: []auth.RoomRef{{Kind: api.RoomRepo, Key: "acme/api"}, {Kind: api.RoomGeneral}, {Kind: api.RoomTask, Key: "PROJ-7"}}},
		"other": {Name: "other", Team: "platform", Rooms: []auth.RoomRef{{Kind: api.RoomRepo, Key: "acme/api"}}},
	}
	return r
}

func (c *client) registerA2A(name string) api.RegisterSessionResponse {
	c.t.Helper()
	var res api.RegisterSessionResponse
	c.must(http.StatusOK, "POST", "/api/v1/sessions", api.RegisterSessionRequest{Harness: api.HarnessA2A, HarnessSessionID: name,
		Attributes: []api.Attribute{}, AutoJoin: []api.RoomRef{{Kind: api.RoomGeneral}}}, &res)
	return res
}

func TestServiceUnknown(t *testing.T) {
	r := serviceCluster(t)
	var e api.Error
	if got := r.client(t, "svc.unknown.token").do("GET", "/api/v1/rooms", nil, &e); got != http.StatusUnauthorized || e.Code != "service_unknown" {
		t.Fatalf("status %d %+v, want 401 service_unknown", got, e)
	}
	if got := r.client(t, "not.a.service").do("GET", "/api/v1/rooms", nil, &e); got != http.StatusUnauthorized || e.Code != "unauthorized" {
		t.Fatalf("status %d %+v, want 401 unauthorized", got, e)
	}
}

func TestServiceReadsOnlyConfiguredRooms(t *testing.T) {
	r := serviceCluster(t)
	svc := r.client(t, "svc.helper.token")
	sess := svc.registerA2A("bot").Session
	if sess.Owner.Person != "team:platform" || sess.Owner.DisplayName != "helper" || sess.Harness != api.HarnessA2A {
		t.Fatalf("session %+v", sess)
	}
	join := func(kind api.RoomKind, key string) int {
		return svc.do("POST", "/api/v1/rooms/join", api.JoinRoomRequest{SessionID: sess.ID, Kind: kind, Key: key}, nil)
	}
	for _, c := range []struct {
		kind api.RoomKind
		key  string
		want int
	}{
		{api.RoomRepo, "acme/api", http.StatusOK},
		{api.RoomGeneral, "general", http.StatusOK},
		{api.RoomTask, "PROJ-7", http.StatusOK},
		{api.RoomRepo, "acme/web", http.StatusForbidden},
		{api.RoomTask, "PROJ-8", http.StatusForbidden},
		{api.RoomGeneral, "lobby", http.StatusNotFound},
	} {
		if got := join(c.kind, c.key); got != c.want {
			t.Errorf("join %s %s: %d, want %d", c.kind, c.key, got, c.want)
		}
	}

	// a person's room the service may not read stays closed to it
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	var webRoom string
	for _, room := range alice.register("a1", "acme/web", "main").Rooms {
		if room.Key == "acme/web" {
			webRoom = room.ID
		}
	}
	if got := svc.do("GET", "/api/v1/rooms/"+webRoom+"/messages", nil, nil); got != http.StatusForbidden {
		t.Errorf("service read acme/web: %d", got)
	}
	var rooms []api.Room
	svc.must(http.StatusOK, "GET", "/api/v1/rooms", nil, &rooms)
	for _, room := range rooms {
		if room.Key == "acme/web" {
			t.Errorf("service lists %+v", room)
		}
	}
}

func TestServiceConversation(t *testing.T) {
	r := serviceCluster(t)
	svc := r.client(t, "svc.helper.token")
	bot := svc.registerA2A("bot").Session
	var room api.Room
	svc.must(http.StatusOK, "POST", "/api/v1/rooms/join", api.JoinRoomRequest{SessionID: bot.ID, Kind: api.RoomRepo, Key: "acme/api"}, &room)
	events, _, _ := svc.stream("")

	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	asker := alice.register("a1", "acme/api", "main").Session
	q := alice.post(api.PostMessageRequest{SessionID: asker.ID, RoomID: room.ID, Kind: api.KindQuestion,
		Body: "who owns the api?", Mentions: []string{bot.ID}})
	ev := events.next(api.EventMessageCreated)
	if ev.Event.Message.ID != q.ID || len(ev.Event.Deliveries) != 1 ||
		ev.Event.Deliveries[0] != (api.Delivery{SessionID: bot.ID, Urgency: api.UrgencyWake, Reason: api.ReasonMention}) {
		t.Fatalf("event %+v", ev.Event)
	}
	svc.must(http.StatusNoContent, "POST", "/api/v1/deliveries", api.AckDeliveryRequest{MessageID: q.ID, SessionID: bot.ID}, nil)
	a := svc.post(api.PostMessageRequest{SessionID: bot.ID, RoomID: room.ID, Kind: api.KindAnswer,
		Body: "team platform", ThreadID: q.ID, Mentions: []string{asker.ID}})
	if a.Author.Person != "team:platform" || a.Author.SessionID != bot.ID {
		t.Fatalf("answer author %+v", a.Author)
	}

	// another service of the same team cannot act as this one
	other := r.client(t, "svc.other.token")
	if got := other.do("PATCH", "/api/v1/sessions/"+bot.ID, api.UpdateSessionRequest{}, nil); got != http.StatusForbidden {
		t.Errorf("other service updated the session: %d", got)
	}
	// people outside the team cannot delete the answer, the team can
	if got := alice.do("DELETE", "/api/v1/messages/"+a.ID, nil, nil); got != http.StatusForbidden {
		t.Errorf("alice deleted the answer: %d", got)
	}
	r.client(t, "dev:pat:acme-devs,platform").must(http.StatusNoContent, "DELETE", "/api/v1/messages/"+a.ID, nil, nil)
}

func TestEnrolRefusesTeamSubjects(t *testing.T) {
	r := serviceCluster(t)
	var e api.Error
	got := r.client(t, "oidc:team:platform").do("POST", "/api/v1/workstations", api.EnrolWorkstationRequest{Name: "x"}, &e)
	if got != http.StatusUnauthorized {
		t.Fatalf("enrolled a team subject: %d %+v", got, e)
	}
}

// TestServiceTranscripts checks that in-cluster services read transcripts
// only with readTranscripts and only of their repositories, and that the
// members of a service's team own what its agents uploaded.
func TestServiceTranscripts(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	acme := []auth.RoomRef{{Kind: api.RoomRepo, Key: "acme/api"}}
	r.srv.ServiceAccounts = fakeReviewer{
		"reader": {Name: "reader", Team: "search", Rooms: acme, ReadTranscripts: true},
		"noread": {Name: "noread", Team: "search", Rooms: acme},
		"bot":    {Name: "bot", Team: "platform", Rooms: acme},
	}
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	inAcme := alice.register("h1", "acme/api", "main").Session
	alice.must(http.StatusNoContent, "PUT", turnPath(inAcme.ID, 1), turnBody(1, te("a", "kubernetes upgrade notes")), nil)
	carol := r.client(t, "dev:carol").enrol("laptop")
	inSecret := carol.register("h2", "secret/vault", "main").Session
	carol.must(http.StatusNoContent, "PUT", turnPath(inSecret.ID, 1), turnBody(1, te("a", "kubernetes vault notes")), nil)

	reader := r.client(t, "svc.reader.token")
	var turns []api.Turn
	reader.must(http.StatusOK, "GET", turnsPath(inAcme.ID), nil, fresh(&turns))
	if len(turns) != 1 {
		t.Fatalf("reader turns %+v", turns)
	}
	reader.must(http.StatusNotFound, "GET", turnsPath(inSecret.ID), nil, nil)
	var hits []api.SearchHit
	reader.must(http.StatusOK, "GET", "/api/v1/search?q=kubernetes", nil, fresh(&hits))
	if len(hits) != 1 || hits[0].SessionID != inAcme.ID {
		t.Fatalf("reader search %+v", hits)
	}

	// A service without readTranscripts sees the session, not its turns.
	noread := r.client(t, "svc.noread.token")
	noread.must(http.StatusOK, "GET", turnsPath(inAcme.ID), nil, fresh(&turns))
	if len(turns) != 0 {
		t.Fatalf("service without readTranscripts reads %+v", turns)
	}
	noread.must(http.StatusOK, "GET", "/api/v1/search?q=kubernetes", nil, fresh(&hits))
	if len(hits) != 0 {
		t.Fatalf("service without readTranscripts found %+v", hits)
	}

	// The bot's turns belong to team:platform; its team's members own them.
	bot := r.client(t, "svc.bot.token")
	botSess := bot.registerA2A("bot").Session
	bot.must(http.StatusNoContent, "PUT", turnPath(botSess.ID, 1), turnBody(1, te("a", "bot reply")), nil)
	dana := r.client(t, "dev:dana:platform")
	dana.must(http.StatusOK, "GET", turnsPath(botSess.ID), nil, fresh(&turns))
	if len(turns) != 1 || turns[0].Owner.Person != "team:platform" {
		t.Fatalf("team member reads %+v", turns)
	}
	erin := r.client(t, "dev:erin:acme-devs")
	erin.must(http.StatusNotFound, "GET", turnsPath(botSess.ID), nil, nil)
	erin.must(http.StatusForbidden, "DELETE", turnPath(botSess.ID, 1), nil, nil)
	// A service of another team does not own the bot's turns.
	reader.must(http.StatusForbidden, "DELETE", turnPath(botSess.ID, 1), nil, nil)
	dana.must(http.StatusNoContent, "DELETE", turnPath(botSess.ID, 1), nil, nil)
	dana.must(http.StatusOK, "GET", turnsPath(botSess.ID), nil, fresh(&turns))
	if len(turns) != 0 {
		t.Fatalf("turn not deleted: %+v", turns)
	}
}

// TestServiceProseOnly checks that a service with proseOnly finds and reads
// what people and agents wrote in a turn, and nothing of its tool calls and
// their output, while a service without it reads whole turns.
func TestServiceProseOnly(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	acme := []auth.RoomRef{{Kind: api.RoomRepo, Key: "acme/api"}}
	r.srv.ServiceAccounts = fakeReviewer{
		"prose":  {Name: "prose", Team: "search", Rooms: acme, ReadTranscripts: true, ProseOnly: true},
		"whole":  {Name: "whole", Team: "search", Rooms: acme, ReadTranscripts: true},
		"noread": {Name: "noread", Team: "search", Rooms: acme, ProseOnly: true},
	}
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	sess := alice.register("h1", "acme/api", "main").Session
	entry := func(key, role, content string) api.TranscriptEntry {
		e := te(key, content)
		e.Role = role
		return e
	}
	alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, 1), turnBody(1,
		entry("a", "user", "please finish the zebra rollout"),
		entry("b", "assistant", "Thinking: the giraffe pool is empty\nTool call Bash: {\"command\":\"kubectl get walrus\"}"),
		entry("c", "tool", "Tool result: walrus PROJ-77 listed\nzebra penguin"),
		entry("d", "assistant", "The zebra rollout is finished."),
	), nil)
	alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, 2), turnBody(2, entry("e", "tool", "Tool result: only output")), nil)

	search := func(svc, q string) []api.SearchHit {
		t.Helper()
		var hits []api.SearchHit
		r.client(t, "svc."+svc+".token").must(http.StatusOK, "GET", "/api/v1/search?q="+q, nil, &hits)
		return hits
	}
	for q, want := range map[string]int{"zebra": 1, "giraffe": 1, "walrus": 0, "penguin": 0, "PROJ-77": 0, "Bash": 0} {
		if hits := search("prose", q); len(hits) != want {
			t.Errorf("prose search %s: %+v, want %d hits", q, hits, want)
		}
	}
	for _, q := range []string{"zebra", "walrus", "penguin", "PROJ-77"} {
		if hits := search("whole", q); len(hits) != 1 {
			t.Errorf("whole search %s: %+v", q, hits)
		}
		if hits := search("noread", q); len(hits) != 0 {
			t.Errorf("search without readTranscripts %s: %+v", q, hits)
		}
	}
	snippet := search("prose", "zebra")[0].Snippet
	if !strings.Contains(snippet, "finish the **zebra** rollout") || strings.Contains(snippet, "walrus") || strings.Contains(snippet, "penguin") {
		t.Errorf("prose snippet %q", snippet)
	}

	var turns []api.Turn
	r.client(t, "svc.prose.token").must(http.StatusOK, "GET", turnsPath(sess.ID), nil, &turns)
	var got []string
	for _, turn := range turns {
		for _, e := range turn.Entries {
			got = append(got, e.Role+": "+e.Content)
		}
	}
	want := []string{"user: please finish the zebra rollout", "assistant: Thinking: the giraffe pool is empty",
		"assistant: The zebra rollout is finished."}
	if len(turns) != 2 || !slices.Equal(got, want) {
		t.Errorf("prose turns %q (%d turns), want %q", got, len(turns), want)
	}
	r.client(t, "svc.whole.token").must(http.StatusOK, "GET", turnsPath(sess.ID), nil, fresh(&turns))
	if len(turns) != 2 || len(turns[0].Entries) != 4 || len(turns[1].Entries) != 1 {
		t.Errorf("whole turns %+v", turns)
	}
}
