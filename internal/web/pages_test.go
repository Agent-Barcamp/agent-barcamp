package web_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// An Ask names whom it asks: the composer offers the people and sessions
// in the room, and an Ask that names nobody is refused with its text kept,
// because it would reach nobody.
func TestAskNamesWhom(t *testing.T) {
	a := newApp(t, options{})
	_, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	bSess, _ := a.register(bobDev, "b1", "acme/api", "Metrics for rejected requests")
	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/rooms/" + room.ID)
	for _, want := range []string{`class="askees"`, "Ask whom", `name="mention" value="bob"`, `name="mention" value="` + bSess.ID + `"`,
		"Metrics for rejected requests"} {
		if !strings.Contains(body, want) {
			t.Errorf("composer lacks %q", want)
		}
	}
	if strings.Contains(body, `name="mention" value="alice"`) {
		t.Error("the composer offers to ask oneself")
	}
	token := alice.csrf()
	s, _, page := alice.post("/rooms/"+room.ID+"/messages", url.Values{"csrf": {token}, "kind": {"question"}, "body": {"Who owns refill?"}})
	if s != http.StatusBadRequest || !strings.Contains(page, "Choose whom to ask") || !strings.Contains(page, "Who owns refill?") || !strings.Contains(page, "data-keep-draft") {
		t.Fatalf("an Ask without addressees: %d %s", s, page)
	}
	s, _, _ = alice.post("/rooms/"+room.ID+"/messages", url.Values{"csrf": {token}, "kind": {"question"}, "body": {"Who owns refill?"},
		"mention": {"bob", bSess.ID}})
	if s != http.StatusSeeOther {
		t.Fatalf("an Ask to bob: %d", s)
	}
	var in api.Inbox
	a.apiAs(bobDev, "GET", "/api/v1/me/inbox", nil, &in)
	if len(in.Items) != 1 || in.Items[0].Body != "Who owns refill?" {
		t.Fatalf("bob's inbox %+v", in)
	}
	var deliveries int
	if err := a.pool.QueryRow(context.Background(), "SELECT count(*) FROM deliveries WHERE session_id = $1", bSess.ID).Scan(&deliveries); err != nil || deliveries != 1 {
		t.Fatalf("deliveries to bob's session: %d %v", deliveries, err)
	}
}

// A link to a reply, such as a search hit, opens the reply's whole thread
// at the reply; replying there continues that thread.
func TestReplyLinksOpenTheirThread(t *testing.T) {
	a := newApp(t, options{})
	_, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	q := a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindQuestion, Body: "Which retry budget?", Mentions: []string{"alice"}})
	reply := a.postAs(aliceDev, api.PostMessageRequest{RoomID: room.ID, ThreadID: q.ID, Kind: api.KindAnswer, Body: "The zebra budget"})
	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/search?q=zebra")
	link := "/rooms/" + room.ID + "?thread=" + reply.ID + "#t-" + reply.ID
	if !strings.Contains(body, `href="`+link+`"`) {
		t.Fatalf("search hit link: %s", body)
	}
	req, _ := http.NewRequest("GET", a.url+link, nil)
	resp, err := alice.stay.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/rooms/"+room.ID+"?thread="+q.ID+"#t-"+reply.ID {
		t.Fatalf("reply link: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	_, body, _ = alice.get(link)
	panel := section(t, body, "thread-h")
	if !strings.Contains(panel, "Which retry budget?") || !strings.Contains(panel, "The zebra budget") || !strings.Contains(panel, `id="t-`+reply.ID+`"`) ||
		!strings.Contains(panel, `name="thread" value="`+q.ID+`"`) {
		t.Fatalf("thread of the reply: %s", panel)
	}
	// The conversation and the thread do not share element ids.
	if strings.Count(body, `id="m-`+reply.ID+`"`) != 1 || strings.Count(body, `id="t-`+reply.ID+`"`) != 1 {
		t.Error("message ids repeat on the page")
	}
}

// A thread's reply answers by default only under a question; a reply in
// the conversation says what it replies to.
func TestRepliesSayWhatTheyReplyTo(t *testing.T) {
	a := newApp(t, options{})
	_, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	note := a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "Deployed the **new** limiter to staging today, all green"})
	q := a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindQuestion, Body: "Anyone on refill?", Mentions: []string{"alice"}})
	a.postAs(aliceDev, api.PostMessageRequest{RoomID: room.ID, ThreadID: note.ID, Kind: api.KindNote, Body: "Following up"})
	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/rooms/" + room.ID + "?thread=" + note.ID)
	panel := section(t, body, "thread-h")
	if !strings.Contains(panel, `value="note" id="reply-body-note" checked`) || strings.Contains(panel, `value="answer" id="reply-body-answer" checked`) {
		t.Errorf("reply under a note: %s", panel)
	}
	_, body, _ = alice.get("/rooms/" + room.ID + "?thread=" + q.ID)
	if panel = section(t, body, "thread-h"); !strings.Contains(panel, `value="answer" id="reply-body-answer" checked`) {
		t.Errorf("reply under a question: %s", panel)
	}
	conversation := section(t, body, "conversation-h")
	if !strings.Contains(conversation, "replied to “Deployed the new limiter to staging today, all green”") &&
		!strings.Contains(conversation, "replied to “Deployed the new limiter to staging today, all…”") {
		t.Errorf("the reply does not say what it replies to: %s", conversation)
	}
}

// Opening a room marks where unread messages begin.
func TestUnreadDivider(t *testing.T) {
	a := newApp(t, options{})
	_, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "seen before"})
	alice := a.login("alice", "acme-devs")
	alice.get("/rooms/" + room.ID)
	_, body, _ := alice.get("/rooms/" + room.ID)
	if strings.Contains(body, `id="unread"`) {
		t.Fatal("divider without new messages")
	}
	first := a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "new one"})
	a.postAs(aliceDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "mine"})
	a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "new two"})
	_, body, _ = alice.get("/rooms/" + room.ID)
	d, m := strings.Index(body, `id="unread"`), strings.Index(body, `id="m-`+first.ID+`"`)
	if d < 0 || m < d || strings.Index(body, "seen before") > d {
		t.Fatalf("divider at %d, first new message at %d: %s", d, m, body)
	}
	if !strings.Contains(body, `<a href="#unread">2 new since your last visit</a>`) {
		t.Error("no jump link to the new messages")
	}
}

// Review shows what the scan found and where, says in plain words what
// release and delete do, offers them as buttons and confirms the outcome.
func TestHeldPartReview(t *testing.T) {
	a := newApp(t, options{api: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" && r.URL.Path == "/api/v1/me/inbox" {
				rewrite(next, func(_ *http.Request, v any) any {
					for _, it := range v.(map[string]any)["items"].([]any) {
						if m := it.(map[string]any); m["type"] == api.InboxHeldTurn {
							m["findings"] = []map[string]any{{"rule": "generic-api-key", "entry_key": "k2", "line": 2, "start": 19, "end": 33, "hint": "sk-l…"}}
						}
					}
					return v
				})(w, r)
				return
			}
			if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/turns") {
				// the contract's findings, which this server does not send yet
				rewrite(next, func(_ *http.Request, v any) any {
					for _, turn := range v.([]any) {
						m := turn.(map[string]any)
						if m["quarantined"] == true {
							m["findings"] = []map[string]any{{"rule": "generic-api-key", "entry_key": "k2", "line": 2, "start": 19, "end": 33, "hint": "sk-l…"}}
						}
					}
					return v
				})(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}})
	sess, _ := a.repoRoom(aliceDev, "a1", "acme/api")
	a.uploadTurn(aliceDev, sess.ID, 1, "harmless")
	a.uploadTurn(aliceDev, sess.ID, 2, "deploy it\nexport X=sk-live-123456 now")
	ctx := context.Background()
	for {
		turn, ok, err := a.st.ClaimScan(ctx, time.Minute)
		if err != nil || !ok {
			break
		}
		var rules []string
		if turn.TurnSeq == 2 {
			rules = []string{"generic-api-key"}
		}
		if _, err := a.st.FinishScan(ctx, turn, rules); err != nil {
			t.Fatal(err)
		}
	}
	alice := a.login("alice", "acme-devs")
	_, home, _ := alice.get("/")
	card := section(t, home, "for-you-h")
	for _, want := range []string{"is held for review", "an API key", "<code>sk-l…</code>", "on line 2", "release it to readers of the repository"} {
		if !strings.Contains(card, want) {
			t.Errorf("held card lacks %q: %s", want, card)
		}
	}
	if strings.Contains(card, " turn ") || strings.Contains(card, "turn of") {
		t.Errorf("the held card says turn: %s", card)
	}
	page := "/sessions/" + sess.ID
	_, body, _ := alice.get(page + "?turn=2")
	for _, want := range []string{"Held for review.", "an API key", `<ul class="secret-marks" hidden><li>sk-live-123456</li></ul>`,
		`<button type="submit">Release</button>`, `<button type="submit" class="danger">Delete</button>`,
		"readers of the repository see it and search finds it", "Rotate the secret too", "Release this part of the session?"} {
		if !strings.Contains(body, want) {
			t.Errorf("review lacks %q", want)
		}
	}
	token := alice.csrf()
	_, loc, _ := alice.post(page+"/turns/2/release", url.Values{"csrf": {token}})
	if _, body, _ := alice.get(loc); !strings.Contains(body, "Released. Readers of the repository see this part now") {
		t.Errorf("no notice after release: %s", loc)
	}
	_, loc, _ = alice.post(page+"/turns/1/delete", url.Values{"csrf": {token}})
	if _, body, _ := alice.get(loc); !strings.Contains(body, "Deleted. The part is gone for everyone.") {
		t.Errorf("no notice after delete: %s", loc)
	}
}

// Search labels hits that match only some words, offers more results,
// shows snippets as plain text with the part's role as a label and keeps
// a refused query on the search page with what to change.
func TestSearchResults(t *testing.T) {
	a := newApp(t, options{})
	sess, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	a.postAs(aliceDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "the quokka budget in `client.Do`, see [notes](https://example.com/notes)"})
	a.postAs(aliceDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "only quokka here"})
	a.putTurn(aliceDev, sess.ID, 1, api.TranscriptEntry{At: time.Now(), Role: "user", Content: "find the wombat"})
	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/search?q=quokka+budget")
	if !strings.Contains(body, "matches some words") {
		t.Error("partial hits are not labelled")
	}
	if strings.Contains(body, "`") || strings.Contains(body, "](https") {
		t.Errorf("snippets show Markdown: %s", body)
	}
	_, body, _ = alice.get("/search?q=wombat")
	if !strings.Contains(body, `<span class="role">Prompt</span>`) || strings.Contains(body, "user: ") {
		t.Errorf("transcript snippet role: %s", body)
	}
	if !strings.Contains(body, "&amp;q=wombat#turn-1") {
		t.Error("the transcript link does not carry the search")
	}
	_, page, _ := alice.get("/sessions/" + sess.ID + "?turn=1&q=wombat")
	if !strings.Contains(page, `data-mark="wombat"`) {
		t.Error("the transcript does not get the words to mark")
	}
	s, body, _ := alice.get("/search?q=" + strings.Repeat("x", 501))
	if s != http.StatusBadRequest || !strings.Contains(body, "Search for at most 500 characters.") || !strings.Contains(body, `id="q"`) ||
		strings.Contains(body, "q must be") {
		t.Errorf("refused query: %d %s", s, body)
	}
	_, body, _ = alice.get("/search?q=-x")
	if !strings.Contains(body, "Add a word or phrase to look for") {
		t.Errorf("query of only excluded words: %s", body)
	}
	// Two search forms on one page need different names.
	if !strings.Contains(body, `aria-label="Site"`) || !strings.Contains(body, `aria-label="Search with filters"`) {
		t.Error("search forms share a name")
	}
}

// Just happened keeps to the viewer's rooms, folds one person's routine
// notes and puts warnings and questions first. The server answers every
// room by default, so the page asks for the viewer's rooms by name.
func TestJustHappenedFolds(t *testing.T) {
	a := newApp(t, options{})
	_, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindWarning, Body: "Renaming client.Do"})
	for i := 0; i < 12; i++ {
		_, r := a.register(bobDev, fmt.Sprintf("s%d", i), fmt.Sprintf("acme/svc-%d", i), "bumps")
		a.postAs(bobDev, api.PostMessageRequest{RoomID: r.ID, Kind: api.KindNote, Body: fmt.Sprintf("Bumped %d dependencies", i)})
	}
	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/")
	mine := section(t, body, "happened-h")
	if !strings.Contains(mine, "Renaming client.Do") || strings.Contains(mine, "Bumped") || !strings.Contains(mine, `href="/?scope=all"`) {
		t.Errorf("Just happened in my rooms: %s", mine)
	}
	_, body, _ = alice.get("/?scope=all")
	happened := section(t, body, "happened-h")
	w, n := strings.Index(happened, "Renaming client.Do"), strings.Index(happened, "Bumped 11 dependencies")
	if w < 0 || n < w || strings.Count(happened, "Bumped") != 1 || !strings.Contains(happened, "and 11 more notes by bob") {
		t.Errorf("Just happened in every room: %s", happened)
	}
	if !strings.Contains(happened, `href="/">only my rooms</a>`) {
		t.Error("no way back to my rooms")
	}
}

// Someone without a workstation learns how to connect an agent, on Now
// and on Mine.
func TestFirstRun(t *testing.T) {
	a := newApp(t, options{})
	frank := a.login("frank", "newbies")
	_, body, _ := frank.get("/")
	for _, want := range []string{"Connect your coding agent", "/plugin install agent-barcamp --marketplace Agent-Barcamp/agent-barcamp",
		"/barcamp enrol " + a.url, "codex plugin install agent-barcamp@agent-barcamp", "docs/plugins.md"} {
		if !strings.Contains(body, want) {
			t.Errorf("first run lacks %q", want)
		}
	}
	if _, body, _ := frank.get("/me"); !strings.Contains(body, "Connect Claude Code or Codex") {
		t.Error("Mine has no next step")
	}
	a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	if _, body, _ := a.login("alice", "acme-devs").get("/"); strings.Contains(body, "Connect your coding agent") {
		t.Error("a connected person still sees the first run")
	}
}

// A long session folds its timeline, groups it by day, links each part,
// and its pager lands at the transcript.
func TestLongSession(t *testing.T) {
	a := newApp(t, options{})
	sess, _ := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	t0 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	for seq := 1; seq <= 30; seq++ {
		a.putTurn(aliceDev, sess.ID, seq, api.TranscriptEntry{At: t0.Add(time.Duration(seq) * time.Hour), Role: "user", Content: fmt.Sprintf("prompt %02d", seq)},
			api.TranscriptEntry{At: t0.Add(time.Duration(seq)*time.Hour + 4*time.Minute), Role: "assistant", Content: "done"})
	}
	_, body, _ := a.login("bob", "acme-devs").get("/sessions/" + sess.ID)
	timeline := section(t, body, "timeline-h")
	// Day headings name the UTC day; the page's script regroups them by the
	// reader's day.
	for _, want := range []string{"Show the other 10 prompts", `data-days="timeline"`,
		`<li class="day"><h3><time datetime="2026-12-10T10:00:00Z" data-local="day">Thursday, 10 December 2026</time></h3></li>`,
		`<time datetime="2026-12-11T00:00:00Z" data-local="day">Friday, 11 December 2026</time>`, "data-clock>10:00<"} {
		if !strings.Contains(timeline, want) {
			t.Errorf("timeline lacks %q", want)
		}
	}
	// The transcript's page of parts is grouped by day too: page 2 holds
	// parts 26 to 30, all on 11 December; page 1 spans two days.
	turns := body[strings.Index(body, `id="turns-h"`):]
	if !strings.Contains(body, `data-days="turns"`) || strings.Count(turns, `class="day"`) != 1 ||
		!strings.Contains(turns, `<h3 class="day"><time datetime="2026-12-11T11:00:00Z" data-local="day">Friday, 11 December 2026</time></h3>`) {
		t.Errorf("transcript not grouped by day: %s", turns)
	}
	_, first, _ := a.login("bob", "acme-devs").get("/sessions/" + sess.ID + "?page=1")
	turns = first[strings.Index(first, `id="turns-h"`):]
	if strings.Count(turns, `class="day"`) != 2 || strings.Index(turns, "Thursday, 10 December 2026") > strings.Index(turns, "Friday, 11 December 2026") {
		t.Errorf("first page not grouped by day: %s", turns)
	}
	for _, want := range []string{"?page=1#transcript", `class="kind" href="/sessions/` + sess.ID + `?turn=30#turn-30"`, "4 min"} {
		if !strings.Contains(body, want) {
			t.Errorf("transcript lacks %q", want)
		}
	}
}

// Pages work at phone width: the room's single column cannot grow past the
// screen, an open thread comes first, sessions stack as cards; and every
// message has a heading for screen readers.
func TestNarrowScreensAndHeadings(t *testing.T) {
	a := newApp(t, options{})
	sess, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "hello"})
	alice := a.login("alice", "acme-devs")
	resp, err := a.ts.Client().Get(a.url + "/static/style.css")
	if err != nil {
		t.Fatal(err)
	}
	css, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	for _, want := range []string{".room, .room.with-thread { grid-template-columns: minmax(0, 1fr); }", ".room.with-thread .side { order: -1; }",
		".list.sessions tr", `content: attr(data-label) ": "`} {
		if !strings.Contains(string(css), want) {
			t.Errorf("style.css lacks %q", want)
		}
	}
	_, body, _ := alice.get("/rooms/" + room.ID)
	if !strings.Contains(body, `aria-labelledby="m-`) || !strings.Contains(body, `<h3 class="visually-hidden" id="m-`) || !strings.Contains(body, "Note by bob") {
		t.Error("messages lack headings")
	}
	_, body, _ = alice.get("/sessions?repo=acme/api")
	if !strings.Contains(body, `data-label="Details"`) || strings.Contains(body, "Working on:") {
		t.Errorf("sessions table: %s", body)
	}
	_ = sess
}

// The page's script carries the parts that need a browser: live updates,
// draft keeping, local times, marks, the thread on narrow screens.
func TestPageScript(t *testing.T) {
	a := newApp(t, options{})
	resp, err := a.ts.Client().Get(a.url + "/static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	js, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	for _, want := range []string{`new EventSource("/events"`, "data-keep-draft", "Intl.DateTimeFormat", "data-mark", "secret-marks",
		`getElementById("thread-h")`, "/auth/state", "htmx:responseError"} {
		if !strings.Contains(string(js), want) {
			t.Errorf("app.js lacks %q", want)
		}
	}
}

// Every time on the pages names its instant in datetime and is marked for
// the page's script to show in the reader's time zone: relative times,
// clocks, days and absolute times, the Mine page's tables included.
func TestTimesRenderLocal(t *testing.T) {
	a := newApp(t, options{})
	sess, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "retry budget notes"})
	a.uploadTurn(aliceDev, sess.ID, 1, "the retry budget")
	alice := a.login("alice", "acme-devs")
	if s, _, _ := alice.post("/sessions/"+sess.ID+"/pin", url.Values{"csrf": {alice.csrf()}, "reason": {"incident review"}}); s != http.StatusSeeOther {
		t.Fatalf("pin: %d", s)
	}
	if _, me, _ := alice.get("/me"); !strings.Contains(section(t, me, "ws-h"), `data-local>`) {
		t.Errorf("workstation times are not local: %s", section(t, me, "ws-h"))
	}
	if _, body, _ := alice.get("/sessions/" + sess.ID); !strings.Contains(body, `data-local="date"`) {
		t.Errorf("pin date is not local: %s", body)
	}
	for _, page := range []string{"/", "/rooms/" + room.ID, "/sessions/" + sess.ID, "/sessions", "/me", "/search?q=retry+budget"} {
		_, body, _ := alice.get(page)
		for rest := body; ; {
			i := strings.Index(rest, "<time ")
			if i < 0 {
				break
			}
			tag := rest[i : i+strings.Index(rest[i:], ">")+1]
			rest = rest[i+len(tag):]
			if !strings.Contains(tag, "datetime=") || !strings.Contains(tag, "data-ago") && !strings.Contains(tag, "data-clock") && !strings.Contains(tag, "data-local") {
				t.Errorf("%s: time %s is not shown in local time", page, tag)
			}
		}
	}
}

// Search asks for a page of hits and shows how each matched, how many more
// turns of a session matched, and the next page of hits through the
// server's offset. This server answers a plain list without these fields,
// so the test adds them as the API contract has them.
func TestSearchMatchAndPaging(t *testing.T) {
	var asked []url.Values
	a := newApp(t, options{api: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" || r.URL.Path != "/api/v1/search" {
				next.ServeHTTP(w, r)
				return
			}
			asked = append(asked, r.URL.Query())
			rewrite(next, func(r *http.Request, v any) any {
				hits, _ := v.([]any)
				for i, h := range hits {
					m := h.(map[string]any)
					switch {
					case m["partial"] == true:
						m["match"] = "some"
					case i == 0:
						m["match"] = "phrase"
					default:
						m["match"] = "all"
					}
					if m["type"] == "turn" {
						m["more_in_session"] = 3
					}
				}
				page := map[string]any{"hits": hits}
				if r.URL.Query().Get("offset") == "" {
					page["next_offset"] = 50
				}
				return page
			})(w, r)
		})
	}})
	sess, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	a.postAs(aliceDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "the quokka budget is spent"})
	a.postAs(aliceDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "only quokka here"})
	a.putTurn(aliceDev, sess.ID, 1, api.TranscriptEntry{At: time.Now(), Role: "user", Content: "raise the quokka budget"})
	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/search?q=quokka+budget")
	if len(asked) != 1 || asked[0].Get("format") != "page" || asked[0].Get("offset") != "" {
		t.Fatalf("search asked %v", asked)
	}
	for _, want := range []string{"matches the phrase", "matches every word", "matches some words",
		`<a href="/sessions/` + sess.ID + `?q=quokka%20budget#transcript">3 more in this session</a>`,
		`<a href="/search?offset=50&amp;q=quokka&#43;budget">More results</a>`} {
		if !strings.Contains(body, want) {
			t.Errorf("search page lacks %q: %s", want, body)
		}
	}
	// "more in this session" opens the transcript with the words marked.
	if _, page, _ := alice.get("/sessions/" + sess.ID + "?q=quokka%20budget"); !strings.Contains(page, `id="transcript" open`) ||
		!strings.Contains(page, `data-mark="quokka budget"`) {
		t.Errorf("session page from a search: %s", page)
	}
	_, body, _ = alice.get("/search?offset=50&q=quokka+budget")
	if asked[1].Get("offset") != "50" || asked[1].Get("format") != "page" {
		t.Fatalf("next page asked %v", asked[1])
	}
	if strings.Contains(body, "More results") || !strings.Contains(body, "Results from 51") ||
		!strings.Contains(body, `<a href="/search?q=quokka&#43;budget">First results</a>`) {
		t.Errorf("last page: %s", body)
	}
}

// A room read while its page is hidden stays unread until the page is
// shown again and says how far the reader got.
func TestRoomReadWhenShown(t *testing.T) {
	a := newApp(t, options{})
	_, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	first := a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "one"})
	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/rooms/" + room.ID)
	csrf := csrfPattern.FindStringSubmatch(body)[1]
	unread := func() int {
		var rooms []api.Room
		a.apiAs(aliceDev, "GET", "/api/v1/rooms", nil, &rooms)
		for _, r := range rooms {
			if r.ID == room.ID {
				return r.Unread
			}
		}
		return -1
	}
	second := a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "two"})
	after := fmt.Sprint(first.Seq)
	if s, body, _ := alice.get("/rooms/" + room.ID + "/since?hidden=1&after=" + after); s != http.StatusOK || !strings.Contains(body, "two") {
		t.Fatalf("since while hidden: %d %s", s, body)
	}
	if n := unread(); n != 1 {
		t.Fatalf("a hidden page read the room: unread %d", n)
	}
	if s, _, _ := alice.post("/rooms/"+room.ID+"/read", url.Values{"seq": {fmt.Sprint(second.Seq)}}); s != http.StatusForbidden {
		t.Fatalf("read without the CSRF token: %d", s)
	}
	if s, _, _ := alice.post("/rooms/"+room.ID+"/read", url.Values{"seq": {fmt.Sprint(second.Seq)}}, "X-CSRF-Token", csrf); s != http.StatusNoContent {
		t.Fatalf("read: %d", s)
	}
	if n := unread(); n != 0 {
		t.Fatalf("shown page did not read the room: unread %d", n)
	}
	if s, _, _ := alice.post("/rooms/"+room.ID+"/read", url.Values{"seq": {"x"}}, "X-CSRF-Token", csrf); s != http.StatusBadRequest {
		t.Fatalf("read of a bad seq: %d", s)
	}
	// A shown page reads what arrives, as before.
	a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "three"})
	alice.get("/rooms/" + room.ID + "/since?after=" + fmt.Sprint(second.Seq))
	if n := unread(); n != 0 {
		t.Fatalf("a shown page did not read new messages: unread %d", n)
	}
}
