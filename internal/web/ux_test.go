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
	a.srv.WaitStanding()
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
	if req.SessionID == "" {
		var res api.RegisterSessionResponse
		if a.apiAs(devToken, "POST", "/api/v1/sessions", api.RegisterSessionRequest{Harness: api.HarnessCodex, HarnessSessionID: "fixture", Attributes: []api.Attribute{}}, &res) != 200 {
			a.t.Fatal("fixture session")
		}
		req.SessionID = res.Session.ID
	}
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
	a.register(bobDev, "b2", "acme/web", "Web front end")

	direct := a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, ToSessionID: aSess.ID, Kind: api.KindQuestion,
		Body: "Is the limiter **per key**?", Mentions: []string{aSess.ID}})
	mention := a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, RoomID: room.ID, Kind: api.KindQuestion,
		Body: "Who owns refill?", Mentions: []string{aSess.ID}})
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
		`href="/messages/` + mention.ID + `">asks your session</a> about`, `href="/messages/` + direct.ID + `">asks your session directly</a>`,
		"Is the limiter <strong>per key</strong>?", "Who owns refill?", "Metrics for rejected requests",
		"Ask your session to reply.",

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
	if !strings.Contains(happened, "Load test is green") || !strings.Contains(happened, `href="/messages/`) ||
		!strings.Contains(happened, `href="/responsibilities?scope=repo%3Aacme%2Fapi">acme/api</a>`) {
		t.Errorf("Just happened: %s", happened)
	}
	fire := section(t, body, "fire-h")
	for _, want := range []string{"Rate limiter", "Metrics for rejected requests", "Web front end",
		`href="/?repo=acme%2fapi"`, `href="/sessions/` + bSess.ID + `"`, `href="/responsibilities?scope=repo:acme%2fweb">acme/web</a>`} {
		if !strings.Contains(fire, want) {
			t.Errorf("Around the fire lacks %q", want)
		}
	}
	// A repository's chip narrows the fire to its sessions.
	_, body, _ = alice.get("/?repo=acme/web")
	if fire = section(t, body, "fire-h"); !strings.Contains(fire, "Web front end") || strings.Contains(fire, "Rate limiter") {
		t.Errorf("fire in acme/web: %s", fire)
	}

	token := alice.csrf()
	if strings.Contains(forYou, "<textarea") {
		t.Fatal("personal reply form")
	}
	a.postAs(aliceDev, api.PostMessageRequest{SessionID: aSess.ID, RoomID: room.ID, ThreadID: mention.ID, Kind: api.KindAnswer, Body: "I do"})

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

// A thread reads top to bottom: what it is about, its first message, then
// the replies.
func TestThreadPage(t *testing.T) {
	a := newApp(t, options{})
	mine, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	bSess, _ := a.register(bobDev, "b1", "acme/api", "Metrics for rejected requests")
	sc := api.Scope{Kind: api.ScopePath, Repo: "acme/api", Key: "ci"}
	first := a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, RoomID: room.ID, Kind: api.KindQuestion, Body: "first question", Scope: &sc})
	a.postAs(aliceDev, api.PostMessageRequest{SessionID: mine.ID, RoomID: room.ID, ThreadID: first.ID, Kind: api.KindAnswer, Body: "a reply"})

	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/messages/" + first.ID)
	i, j := strings.Index(body, "first question"), strings.Index(body, "a reply")
	if i < 0 || j < i {
		t.Fatalf("not oldest first (%d %d)", i, j)
	}
	for _, want := range []string{
		"Metrics for rejected requests", `About <a href="/responsibilities?scope=path%3Aacme%2Fapi%3Aci"><code>path:acme/api:ci</code></a>.`,
		"Messages here are kept for 90 days", `name="repo" value="acme/api"`, `data-live-thread="` + first.ID + `"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("thread page lacks %q: %s", want, body)
		}
	}
	for _, unwanted := range []string{"expires", "open thread", "/rooms"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("thread page says %q", unwanted)
		}
	}
	if !timeTag.MatchString(body) {
		t.Error("no relative time with the absolute one in its title")
	}
	if s, _, _ := alice.get("/messages/not-an-id"); s != http.StatusNotFound {
		t.Fatalf("unknown thread: %d", s)
	}
}

// A direct thread says between whom it goes, and only its ends' readers see
// it.
func TestDirectThreadPage(t *testing.T) {
	a := newApp(t, options{})
	mine, _ := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	peer, _ := a.register(bobDev, "b1", "acme/api", "Metrics")
	m := a.postAs(bobDev, api.PostMessageRequest{SessionID: peer.ID, ToSessionID: mine.ID, Kind: api.KindQuestion, Body: "just us"})
	_, body, _ := a.login("alice", "acme-devs").get("/messages/" + m.ID)
	for _, want := range []string{"Direct between ", `<a href="/sessions/` + mine.ID + `">` + mine.SessionHandle, `<a href="/sessions/` + peer.ID + `">` + peer.SessionHandle, "just us"} {
		if !strings.Contains(body, want) {
			t.Errorf("direct thread lacks %q: %s", want, body)
		}
	}
	if s, body, _ := a.login("frank", "newbies").get("/messages/" + m.ID); s != http.StatusNotFound || strings.Contains(body, "just us") {
		t.Errorf("a stranger reads it: %d", s)
	}
}

// Search sits in every page's header and, on a page about a repository, can
// keep to it; a
// match on bold words highlights the words.
func TestSearchEverywhere(t *testing.T) {
	a := newApp(t, options{})
	_, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	_, other := a.register(aliceDev, "a2", "acme/web", "Web")
	a.postAs(aliceDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "Add a **retry budget** now"})
	a.postAs(aliceDev, api.PostMessageRequest{RoomID: other.ID, Kind: api.KindNote, Body: "retry budget on the web"})
	alice := a.login("alice", "acme-devs")
	for _, page := range []string{"/", "/responsibilities", "/sessions", "/me"} {
		_, body, _ := alice.get(page)
		if !strings.Contains(body, `<form class="site-search" method="get" action="/search" role="search" aria-label="Site">`) ||
			!strings.Contains(body, `id="site-q"`) || !strings.Contains(body, `aria-keyshortcuts="/"`) {
			t.Errorf("%s has no header search", page)
		}
	}
	_, body, _ := alice.get("/responsibilities?scope=repo:acme/api")
	if !strings.Contains(body, `name="repo" value="acme/api" checked> in this repository`) {
		t.Error("the repository page's search cannot keep to it")
	}
	_, body, _ = alice.get("/search?q=retry+budget")
	if !strings.Contains(body, "<mark>retry</mark> <mark>budget</mark>") || strings.Contains(body, "<mark> </mark>") {
		t.Errorf("bold match highlighted wrongly: %s", body)
	}
	if !strings.Contains(body, "on the web") {
		t.Error("search without a room misses the other room")
	}
	_, body, _ = alice.get("/search?q=retry+budget&repo=acme/api")
	if strings.Contains(body, "on the web") || !strings.Contains(body, "acme/api") {
		t.Errorf("search in a repository: %s", body)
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
		"<h1>" + sess.SessionHandle + " · Rate limiter", "alice · Claude Code", "acme/api",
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

// The page names the two ends from the message lookup, not from anything
// about where the message is kept, and links only a session the viewer may
// read.
func TestDirectThreadEnds(t *testing.T) {
	var unreadable string
	a := newApp(t, options{api: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case unreadable != "" && r.URL.Path == "/api/v1/sessions/"+unreadable:
				w.WriteHeader(http.StatusNotFound)
			case r.Method == "GET" && strings.Count(r.URL.Path, "/") == 4 && strings.HasPrefix(r.URL.Path, "/api/v1/messages/"):
				rewrite(next, func(_ *http.Request, v any) any {
					if room, ok := v.(map[string]any)["room"].(map[string]any); ok {
						room["key"] = ""
					}
					return v
				})(w, r)
			default:
				next.ServeHTTP(w, r)
			}
		})
	}})
	mine, _ := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	peer, _ := a.register(bobDev, "b1", "acme/api", "Metrics")
	m := a.postAs(bobDev, api.PostMessageRequest{SessionID: peer.ID, ToSessionID: mine.ID, Kind: api.KindQuestion, Body: "just us"})
	unreadable = peer.ID
	_, body, _ := a.login("alice", "acme-devs").get("/messages/" + m.ID)
	for _, want := range []string{"Direct between ", `<a href="/sessions/` + mine.ID + `">` + mine.SessionHandle + " · alice", peer.SessionHandle + " · bob · Metrics"} {
		if !strings.Contains(body, want) {
			t.Errorf("direct thread lacks %q: %s", want, body)
		}
	}
	if strings.Contains(body, `<a href="/sessions/`+peer.ID+`">`) {
		t.Error("links a session the viewer may not read")
	}
}

// A message of the general room from before 0.18.0 is about nothing and not
// direct, and no page makes up either.
func TestGeneralMessageSaysNeither(t *testing.T) {
	a := newApp(t, options{})
	// only operators may use the general room
	const operator = aliceDev + ",ops"
	mine, _ := a.register(operator, "a1", "acme/api", "Rate limiter")
	var general api.JoinRoomResponse
	if s := a.apiAs(operator, "POST", "/api/v1/rooms/join", api.JoinRoomRequest{SessionID: mine.ID, Kind: api.RoomGeneral, Key: "general"}, &general); s != http.StatusOK {
		t.Fatalf("join: %d", s)
	}
	m := a.postAs(operator, api.PostMessageRequest{SessionID: mine.ID, RoomID: general.ID, Kind: api.KindNote, Body: "zebra for everyone"})
	alice := a.login("alice", "acme-devs", "ops")
	for _, path := range []string{"/messages/" + m.ID, "/", "/search?q=zebra", "/me"} {
		_, body, _ := alice.get(path)
		if path == "/" {
			body = section(t, body, "happened-h")
		}
		if !strings.Contains(body, "zebra") {
			t.Errorf("%s lacks the message: %s", path, body)
		}
		for _, unwanted := range []string{"About ", ">about ", "about <a", "direct", "Direct", "general"} {
			if strings.Contains(body, unwanted) {
				t.Errorf("%s says %q: %s", path, unwanted, body)
			}
		}
	}
	// its old room link leads nowhere in particular
	if _, _, final := alice.get("/rooms/" + general.ID); final != "/" {
		t.Errorf("general room link: %s", final)
	}
}
