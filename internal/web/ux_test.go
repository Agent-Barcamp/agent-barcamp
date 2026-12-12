package web_test

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// register registers a session that works on something and joins the
// repository's room.
func (a *app) register(devToken, harnessID, repo, workingOn string) (api.Session, api.Room) {
	a.t.Helper()
	var res api.RegisterSessionResponse
	if s := a.apiAs(devToken, "POST", "/api/v1/sessions", api.RegisterSessionRequest{
		Harness: api.HarnessClaudeCode, HarnessSessionID: harnessID, Repo: repo,
		Attributes: []api.Attribute{{Name: "branch", Label: "Branch", Value: "feat/" + harnessID},
			{Name: "working_on", Label: "Working on", Value: workingOn}},
		AutoJoin: []api.RoomRef{{Kind: api.RoomRepo, Key: repo}}}, &res); s != http.StatusOK {
		a.t.Fatalf("register: %d", s)
	}
	for _, r := range res.Rooms {
		if r.Kind == api.RoomRepo {
			return res.Session, r
		}
	}
	a.t.Fatalf("no repo room in %+v", res.Rooms)
	return api.Session{}, api.Room{}
}

func (a *app) postAs(devToken string, req api.PostMessageRequest) api.Message {
	a.t.Helper()
	var m api.Message
	if s := a.apiAs(devToken, "POST", "/api/v1/messages", req, &m); s != http.StatusOK {
		a.t.Fatalf("post %+v: %d", req, s)
	}
	return m
}

const (
	aliceDev = "dev:alice:acme-devs"
	bobDev   = "dev:bob:acme-devs"
)

// section returns the part of a page from the heading with the given id
// to the end of its section.
func section(t *testing.T, body, id string) string {
	t.Helper()
	i := strings.Index(body, `id="`+id+`"`)
	if i < 0 {
		t.Fatalf("no section %s in %s", id, body)
	}
	rest := body[i:]
	if j := strings.Index(rest, "</section>"); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

// The home page puts what waits for the viewer first: questions that ask
// them, with an answer form and "Put aside", and held turns; then what just
// happened and who is around the fire.
func TestHomeNow(t *testing.T) {
	a := newApp(t, options{})
	aSess, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	bSess, _ := a.register(bobDev, "b1", "acme/api", "Metrics for rejected requests")
	_, web := a.register(bobDev, "b2", "acme/web", "Web front end")
	// a question to alice's session alone stays with the session for ten
	// minutes; this one also asks alice
	direct := a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, ToSessionID: aSess.ID, Kind: api.KindQuestion,
		Body: "Is the limiter **per key**?", Mentions: []string{"alice"}})
	mention := a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, RoomID: room.ID, Kind: api.KindQuestion,
		Body: "Who owns refill?", Mentions: []string{"alice"}})
	a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, RoomID: room.ID, Kind: api.KindNote, Body: "Load test is green"})
	// alice's turn is held for review
	a.uploadTurn(aliceDev, aSess.ID, 1, "deploy with FAKE-KEY")
	ctx := context.Background()
	turn, ok, err := a.st.ClaimScan(ctx, time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim %v %v", ok, err)
	}
	if _, err := a.st.FinishScan(ctx, turn, []string{"FakeKey"}); err != nil {
		t.Fatal(err)
	}

	alice := a.login("alice", "acme-devs")
	s, body, _ := alice.get("/")
	if s != http.StatusOK {
		t.Fatalf("home: %d", s)
	}
	if !strings.Contains(body, `<a href="/" aria-current="page">Now<span class="nav-count"`) {
		t.Error("the header does not mark Now")
	}
	forYou := section(t, body, "for-you-h")
	for _, want := range []string{
		"Is the limiter <strong>per key</strong>?", "Who owns refill?", "Metrics for rejected requests",
		`action="/rooms/` + room.ID + `/messages"`, `name="thread" value="` + mention.ID + `"`,
		`name="kind" value="answer"`, `name="return" value="/"`,
		`action="/inbox/` + direct.ID + `/dismiss"`, ">Put aside<",
		"held for review", `href="/sessions/` + aSess.ID + `?turn=1#turn-1"`, ">Review<",
	} {
		if !strings.Contains(forYou, want) {
			t.Errorf("For you lacks %q", want)
		}
	}
	if strings.Contains(strings.ToLower(body), "quarantine") {
		t.Error("the home page says quarantined")
	}
	happened := section(t, body, "happened-h")
	if !strings.Contains(happened, "Load test is green") || !strings.Contains(happened, `href="/rooms/`+room.ID) {
		t.Errorf("Just happened: %s", happened)
	}
	fire := section(t, body, "fire-h")
	for _, want := range []string{"Rate limiter", "Metrics for rejected requests", "Web front end",
		`href="/?room=` + room.ID + `"`, `href="/sessions/` + bSess.ID + `"`} {
		if !strings.Contains(fire, want) {
			t.Errorf("Around the fire lacks %q", want)
		}
	}
	// A room chip narrows the fire to that room's sessions.
	_, body, _ = alice.get("/?room=" + web.ID)
	if fire = section(t, body, "fire-h"); !strings.Contains(fire, "Web front end") || strings.Contains(fire, "Rate limiter") {
		t.Errorf("fire in acme/web: %s", fire)
	}

	// Answering from the home page posts into the thread and comes back.
	token := alice.csrf()
	s, loc, _ := alice.post("/rooms/"+room.ID+"/messages", url.Values{"csrf": {token}, "kind": {"answer"}, "thread": {mention.ID},
		"body": {"I do"}, "return": {"/"}})
	if s != http.StatusSeeOther || loc != "/" {
		t.Fatalf("answer: %d %s", s, loc)
	}
	// "Put aside" takes a question out.
	if s, loc, _ := alice.post("/inbox/"+direct.ID+"/dismiss", url.Values{"csrf": {token}}); s != http.StatusSeeOther || loc != "/?aside="+direct.ID {
		t.Fatalf("later: %d %s", s, loc)
	}
	var in api.Inbox
	a.apiAs(aliceDev, "GET", "/api/v1/me/inbox", nil, &in)
	if len(in.Items) != 1 || in.Items[0].Type != api.InboxHeldTurn {
		t.Fatalf("inbox after answering and later %+v", in)
	}
	if s, _, _ := alice.post("/inbox/"+direct.ID+"/dismiss", nil); s != http.StatusForbidden {
		t.Fatalf("later without a token: %d", s)
	}
	// Bob sees none of alice's items.
	_, body, _ = a.login("bob", "acme-devs").get("/")
	if strings.Contains(section(t, body, "for-you-h"), "held for review") {
		t.Fatal("bob sees alice's held turn")
	}
}

var timeTag = regexp.MustCompile(`<time datetime="[^"]+" title="\d{4}-\d{2}-\d{2} \d{2}:\d{2} UTC"[^>]*>[^<]*ago|<time datetime="[^"]+" title="\d{4}-\d{2}-\d{2} \d{2}:\d{2} UTC"[^>]*>just now`)

// A room reads top to bottom, oldest first, with the composer at the foot;
// a thread opens beside the conversation, and viewing marks the room read.
func TestRoomConversation(t *testing.T) {
	a := newApp(t, options{})
	_, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	bSess, _ := a.register(bobDev, "b1", "acme/api", "Metrics for rejected requests")
	first := a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, RoomID: room.ID, Kind: api.KindQuestion, Body: "first question"})
	a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, ThreadID: first.ID, Kind: api.KindAnswer, Body: "a reply"})
	a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindWarning, Body: "second warning"})

	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/rooms/" + room.ID)
	i, j := strings.Index(body, "first question"), strings.Index(body, "second warning")
	composer := strings.Index(body, `class="composer"`)
	if i < 0 || j < i || composer < j {
		t.Fatalf("not oldest first with the composer at the foot (%d %d %d)", i, j, composer)
	}
	for _, want := range []string{
		`<input type="radio" name="kind" value="note" id="kind-note" checked>`, ">Note<",
		`value="question"`, ">Ask<", `value="warning"`, ">Warning<",
		"Metrics for rejected requests", `href="/rooms/` + room.ID + `?thread=` + first.ID, "1 reply",
		"Messages here are kept for 90 days",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("room page lacks %q", want)
		}
	}
	if strings.Contains(body, "expires") {
		t.Error("messages still show their expiry")
	}
	if !timeTag.MatchString(body) {
		t.Error("no relative time with the absolute one in its title")
	}
	var rooms []api.Room
	a.apiAs(aliceDev, "GET", "/api/v1/rooms", nil, &rooms)
	if len(rooms) != 1 || rooms[0].Unread != 0 {
		t.Fatalf("viewing did not mark the room read: %+v", rooms)
	}

	// The thread opens beside the conversation, with a reply form.
	_, body, _ = alice.get("/rooms/" + room.ID + "?thread=" + first.ID)
	panel := section(t, body, "thread-h")
	if !strings.Contains(panel, "first question") || !strings.Contains(panel, "a reply") ||
		!strings.Contains(panel, `name="thread" value="`+first.ID+`"`) || !strings.Contains(body, "second warning") {
		t.Fatalf("thread panel: %s", panel)
	}
	if !strings.Contains(panel, `href="/rooms/`+room.ID+`"`) {
		t.Error("the thread panel cannot be closed")
	}
	token := alice.csrf()
	s, loc, _ := alice.post("/rooms/"+room.ID+"/messages", url.Values{"csrf": {token}, "kind": {"answer"}, "thread": {first.ID}, "body": {"thanks"}})
	if s != http.StatusSeeOther || loc != "/rooms/"+room.ID+"?thread="+first.ID {
		t.Fatalf("reply: %d %s", s, loc)
	}
	if s, _, _ := alice.get("/rooms/" + room.ID + "?thread=not-an-id"); s != http.StatusNotFound {
		t.Fatalf("unknown thread: %d", s)
	}
}

// The room list puts the most recent room first, with unread counts and
// who is there.
func TestRoomList(t *testing.T) {
	a := newApp(t, options{})
	_, apiRoom := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	_, webRoom := a.register(aliceDev, "a2", "acme/web", "Web")
	a.register(bobDev, "b1", "acme/web", "Metrics")
	a.postAs(bobDev, api.PostMessageRequest{RoomID: apiRoom.ID, Kind: api.KindNote, Body: "one"})
	a.postAs(bobDev, api.PostMessageRequest{RoomID: webRoom.ID, Kind: api.KindNote, Body: "two"})
	a.postAs(bobDev, api.PostMessageRequest{RoomID: webRoom.ID, Kind: api.KindNote, Body: "three"})
	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/rooms")
	i, j := strings.Index(body, `href="/rooms/`+webRoom.ID), strings.Index(body, `href="/rooms/`+apiRoom.ID)
	if i < 0 || j < i {
		t.Fatalf("not most recent first: %s", body)
	}
	for _, want := range []string{`<span class="unread">2<span class="visually-hidden"> unread</span></span>`, "bob", "alice, bob"} {
		if !strings.Contains(body, want) {
			t.Errorf("room list lacks %q", want)
		}
	}
}

// Search sits in every page's header and, in a room, can keep to it; a
// match on bold words highlights the words.
func TestSearchEverywhere(t *testing.T) {
	a := newApp(t, options{})
	_, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	_, other := a.register(aliceDev, "a2", "acme/web", "Web")
	a.postAs(aliceDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "Add a **retry budget** now"})
	a.postAs(aliceDev, api.PostMessageRequest{RoomID: other.ID, Kind: api.KindNote, Body: "retry budget on the web"})
	alice := a.login("alice", "acme-devs")
	for _, page := range []string{"/", "/rooms", "/sessions", "/me"} {
		_, body, _ := alice.get(page)
		if !strings.Contains(body, `<form class="site-search" method="get" action="/search" role="search" aria-label="Site">`) ||
			!strings.Contains(body, `id="site-q"`) || !strings.Contains(body, `aria-keyshortcuts="/"`) {
			t.Errorf("%s has no header search", page)
		}
	}
	_, body, _ := alice.get("/rooms/" + room.ID)
	if !strings.Contains(body, `name="room" value="`+room.ID+`"`) || !strings.Contains(body, "in this room") {
		t.Error("the room page's search cannot keep to the room")
	}
	_, body, _ = alice.get("/search?q=retry+budget")
	if !strings.Contains(body, "<mark>retry</mark> <mark>budget</mark>") || strings.Contains(body, "<mark> </mark>") {
		t.Errorf("bold match highlighted wrongly: %s", body)
	}
	if !strings.Contains(body, "on the web") {
		t.Error("search without a room misses the other room")
	}
	_, body, _ = alice.get("/search?q=retry+budget&room=" + room.ID)
	if strings.Contains(body, "on the web") || !strings.Contains(body, "acme/api") {
		t.Errorf("search in a room: %s", body)
	}
}

// The session page tells the session's story: its name and state, who,
// where and when on one line, the summary and a compact timeline whose
// prompt lines are plain text; the full transcript waits behind a
// disclosure.
func TestSessionStory(t *testing.T) {
	a := newApp(t, options{})
	sess, _ := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	t0 := time.Now().UTC().Add(-time.Hour)
	a.putTurn(aliceDev, sess.ID, 1, api.TranscriptEntry{At: t0, Role: "user", Content: "Add a **retry budget** to `client.go`"},
		api.TranscriptEntry{At: t0.Add(time.Second), Role: "assistant", Content: "Tool call Edit: {\"file_path\":\"client.go\"}"})
	bob := a.login("bob", "acme-devs")
	_, body, _ := bob.get("/sessions/" + sess.ID)
	for _, want := range []string{
		"<h1>Rate limiter", "alice · Claude Code", "acme/api",
		`aria-labelledby="timeline-h"`, "Add a retry budget to client.go",
		"1 tool call", "<summary>Show the full transcript</summary>", "The transcript is kept for 90 days",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("session page lacks %q", want)
		}
	}
	timeline := section(t, body, "timeline-h")
	if strings.Contains(timeline, "**") || strings.Contains(timeline, "`") {
		t.Errorf("timeline shows raw Markdown: %s", timeline)
	}
}

// A question says whom it asks in the terminal's words: the person, or
// one of their sessions, directly or in a room; the answer is the
// person's own, and "Put aside" names the same act on every side.
func TestAskWording(t *testing.T) {
	sessions := false
	a := newApp(t, options{api: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !sessions || r.Method != "GET" || r.URL.Path != "/api/v1/me/inbox" {
				next.ServeHTTP(w, r)
				return
			}
			rewrite(next, func(_ *http.Request, v any) any {
				for _, it := range v.(map[string]any)["items"].([]any) {
					it.(map[string]any)["reason"] = api.ReasonUnanswered
				}
				return v
			})(w, r)
		})
	}})
	aSess, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	bSess, _ := a.register(bobDev, "b1", "acme/api", "Metrics")
	a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, ToSessionID: aSess.ID, Kind: api.KindQuestion, Body: "per key?", Mentions: []string{"alice"}})
	a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, RoomID: room.ID, Kind: api.KindQuestion, Body: "refill?", Mentions: []string{"alice"}})
	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/")
	forYou := section(t, body, "for-you-h")
	for _, want := range []string{"For you · <span", ">asks you directly</a>", "asks you in <a", `placeholder="Answer bob as yourself"`, ">Put aside</button>"} {
		if !strings.Contains(forYou, want) {
			t.Errorf("For you lacks %q: %s", want, forYou)
		}
	}
	sessions = true
	_, body, _ = alice.get("/")
	forYou = section(t, body, "for-you-h")
	for _, want := range []string{">asks your session directly</a>", "asks your session in <a"} {
		if !strings.Contains(forYou, want) {
			t.Errorf("For you lacks %q: %s", want, forYou)
		}
	}
}
