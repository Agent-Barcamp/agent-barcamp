package web_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// The web UI reads and manages; it sends no messages.
func TestNoComposer(t *testing.T) {
	a := newApp(t, options{})
	_, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	q := a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindQuestion, Body: "Anyone on refill?"})
	a.postAs(aliceDev, api.PostMessageRequest{RoomID: room.ID, ThreadID: q.ID, Kind: api.KindAnswer, Body: "Following up"})
	alice := a.login("alice", "acme-devs")
	for _, path := range []string{"/messages/" + q.ID, "/responsibilities?scope=repo:acme/api"} {
		if _, body, _ := alice.get(path); strings.Contains(body, "<textarea") || strings.Contains(body, "class=\"composer\"") {
			t.Errorf("%s has a composer", path)
		}
	}
}

// A link to a reply opens its thread with the reply marked, also when
// newer replies fill the page.
func TestReplyLinksOpenTheirThread(t *testing.T) {
	a := newApp(t, options{})
	_, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	q := a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindQuestion, Body: "Which retry budget?"})
	reply := a.postAs(aliceDev, api.PostMessageRequest{RoomID: room.ID, ThreadID: q.ID, Kind: api.KindAnswer, Body: "The zebra budget"})
	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/search?q=zebra")
	if !strings.Contains(body, `href="/messages/`+reply.ID+`"`) {
		t.Fatalf("search hit link: %s", body)
	}
	marked := `id="m-` + reply.ID + `" data-seq="` + fmt.Sprint(reply.Seq) + `" data-target aria-current="true"`
	_, body, _ = alice.get("/messages/" + reply.ID)
	if !strings.Contains(body, "Which retry budget?") || !strings.Contains(body, marked) || strings.Count(body, "data-target") != 1 {
		t.Fatalf("thread of the reply: %s", body)
	}

	var writer api.Session
	for i := range 60 {
		// a session may post only so much in a short time
		if i%15 == 0 {
			writer, _ = a.register(aliceDev, fmt.Sprintf("writer-%d", i), "acme/api", "test")
		}
		a.postAs(aliceDev, api.PostMessageRequest{SessionID: writer.ID, RoomID: room.ID, ThreadID: q.ID, Kind: api.KindNote, Body: fmt.Sprintf("later %02d", i)})
	}
	_, body, _ = alice.get("/messages/" + q.ID)
	older := regexp.MustCompile(`href="(/messages/` + q.ID + `\?before=\d+)">Earlier replies</a>`).FindStringSubmatch(body)
	if older == nil || !strings.Contains(body, "Which retry budget?") || !strings.Contains(body, "later 59") || strings.Contains(body, "The zebra budget") {
		t.Fatalf("newest page: %v %s", older, body)
	}
	_, body, _ = alice.get(older[1])
	if !strings.Contains(body, "Which retry budget?") || !strings.Contains(body, "The zebra budget") || strings.Contains(body, "later 59") ||
		!strings.Contains(body, "Newest replies</a>") || strings.Contains(body, "data-newest-seq") {
		t.Fatalf("earlier page: %s", body)
	}
	_, body, _ = alice.get("/messages/" + reply.ID)
	if !strings.Contains(body, marked) || !strings.Contains(body, "Which retry budget?") {
		t.Fatalf("an old reply is not shown: %s", body)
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

// Just happened shows what is the viewer's, newest first, one line for every
// message, and on request everything they may read.
func TestJustHappenedScope(t *testing.T) {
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
	if !strings.Contains(mine, "Renaming client.Do") || strings.Contains(mine, "Bumped") ||
		!strings.Contains(mine, `<span aria-current="true">Mine</span> · <a href="/?scope=all">Everything</a>`) {
		t.Errorf("Mine: %s", mine)
	}
	_, body, _ = alice.get("/?scope=all")
	all := section(t, body, "happened-h")
	w, n := strings.Index(all, "Renaming client.Do"), strings.Index(all, "Bumped 11 dependencies")
	if n < 0 || w < n || strings.Count(all, "Bumped") != 12 ||
		!strings.Contains(all, `<a href="/">Mine</a> · <span aria-current="true">Everything</span>`) {
		t.Errorf("Everything: %s", all)
	}
	// carl works nowhere yet, but may read what others wrote
	_, body, _ = a.login("carl", "acme-devs").get("/")
	if empty := section(t, body, "happened-h"); !strings.Contains(empty, `Nothing yet of yours. <a href="/?scope=all">See everything</a>.`) {
		t.Errorf("an empty Mine does not point on: %s", empty)
	}
	stranger := a.login("frank", "newbies")
	for _, path := range []string{"/", "/?scope=all"} {
		_, body, _ = stranger.get(path)
		if happened := section(t, body, "happened-h"); !strings.Contains(happened, "Nothing yet that you may read.") ||
			strings.Contains(happened, "See everything") || strings.Contains(body, "acme/") {
			t.Errorf("a stranger's %s: %s", path, happened)
		}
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

// Older replies are offered exactly when there are some, and a page that
// fell far behind reloads.
func TestThreadPaging(t *testing.T) {
	a := newApp(t, options{})
	_, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	q := a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindQuestion, Body: "the first message"})
	var writer api.Session
	reply := func(i int) {
		// a session may post only so much in a short time
		if i%15 == 0 {
			writer, _ = a.register(aliceDev, fmt.Sprintf("writer-%d", i), "acme/api", "test")
		}
		a.postAs(aliceDev, api.PostMessageRequest{SessionID: writer.ID, RoomID: room.ID, ThreadID: q.ID, Kind: api.KindNote, Body: fmt.Sprintf("reply %02d", i)})
	}
	for i := range 50 {
		reply(i)
	}
	alice := a.login("alice", "acme-devs")
	reloads := func(want string) {
		req, _ := http.NewRequest("GET", fmt.Sprintf("%s/messages/%s/since?after=%d", a.url, q.ID, q.Seq), nil)
		resp, err := alice.stay.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if got := resp.Header.Get("X-Barcamp-Reload"); got != want {
			t.Errorf("reload %q, want %q", got, want)
		}
	}
	_, body, _ := alice.get("/messages/" + q.ID)
	if !strings.Contains(body, "the first message") || !strings.Contains(body, "reply 00") || strings.Contains(body, "Earlier replies") {
		t.Fatalf("a full page without older replies: %s", body)
	}
	reloads("") // a full page of new replies is all of them
	reply(50)
	reloads("1")
	_, body, _ = alice.get("/messages/" + q.ID)
	older := regexp.MustCompile(`href="(/messages/` + q.ID + `\?before=\d+)">Earlier replies</a>`).FindStringSubmatch(body)
	if older == nil || strings.Contains(body, "reply 00") {
		t.Fatalf("no way to the older reply: %s", body)
	}
	if _, body, _ = alice.get(older[1]); !strings.Contains(body, "the first message") || !strings.Contains(body, "reply 00") ||
		strings.Contains(body, "reply 01") || strings.Contains(body, "Earlier replies") {
		t.Fatalf("oldest page: %s", body)
	}
}

// Pages work at phone width: sessions stack as cards; and every message has
// a heading for screen readers.
func TestNarrowScreensAndHeadings(t *testing.T) {
	a := newApp(t, options{})
	sess, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	hello := a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "hello"})
	alice := a.login("alice", "acme-devs")
	resp, err := a.ts.Client().Get(a.url + "/static/style.css")
	if err != nil {
		t.Fatal(err)
	}
	css, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	for _, want := range []string{".list.cards tr", `content: attr(data-label) ": "`} {
		if !strings.Contains(string(css), want) {
			t.Errorf("style.css lacks %q", want)
		}
	}
	_, body, _ := alice.get("/messages/" + hello.ID)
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
// draft keeping, local times, marks.
func TestPageScript(t *testing.T) {
	a := newApp(t, options{})
	resp, err := a.ts.Client().Get(a.url + "/static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	js, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	for _, want := range []string{`new EventSource("/events"`, "data-keep-draft", "Intl.DateTimeFormat", "data-mark", "secret-marks",
		"data-live-thread", "data-live-scope", "/auth/state", "htmx:responseError"} {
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
	note := a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "retry budget notes"})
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
	for _, page := range []string{"/", "/messages/" + note.ID, "/sessions/" + sess.ID, "/sessions", "/me", "/search?q=retry+budget"} {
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

// Search shows how each hit matched, how many more turns of a session
// matched, and the next page of hits through the server's offset.
func TestSearchMatchAndPaging(t *testing.T) {
	a := newApp(t, options{})
	sess, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	a.postAs(aliceDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "the quokka budget is spent"})
	a.postAs(aliceDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "budget talk about the quokka"})
	a.postAs(aliceDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "only quokka here"})
	for seq := 1; seq <= 3; seq++ {
		a.putTurn(aliceDev, sess.ID, seq, api.TranscriptEntry{At: time.Now(), Role: "user", Content: fmt.Sprintf("raise the quokka budget, step %d", seq)})
	}
	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/search?q=quokka+budget")
	for _, want := range []string{"matches the phrase", "matches every word", "matches some words",
		`<a href="/sessions/` + sess.ID + `?q=quokka%20budget#transcript">2 more in this session</a>`} {
		if !strings.Contains(body, want) {
			t.Errorf("search page lacks %q: %s", want, body)
		}
	}
	if strings.Contains(body, "More results") {
		t.Error("More results without more hits")
	}
	// "more in this session" opens the transcript with the words marked.
	if _, page, _ := alice.get("/sessions/" + sess.ID + "?q=quokka%20budget"); !strings.Contains(page, `id="transcript" open`) ||
		!strings.Contains(page, `data-mark="quokka budget"`) {
		t.Errorf("session page from a search: %s", page)
	}
	for i := 0; i < 55; i++ {
		writer, _ := a.register(aliceDev, fmt.Sprintf("writer-%d", i/20), "acme/api", "test")
		a.postAs(aliceDev, api.PostMessageRequest{SessionID: writer.ID, RoomID: room.ID, Kind: api.KindNote, Body: fmt.Sprintf("wombat %d", i)})
	}
	_, body, _ = alice.get("/search?q=wombat")
	if !strings.Contains(body, `<a href="/search?offset=50&amp;q=wombat">More results</a>`) {
		t.Fatalf("no way to more results: %s", body)
	}
	_, body, _ = alice.get("/search?offset=50&q=wombat")
	if strings.Contains(body, "More results") || !strings.Contains(body, "Results from 51") ||
		!strings.Contains(body, `<a href="/search?q=wombat">First results</a>`) || strings.Count(body, `<article class="hit"`) != 5 {
		t.Errorf("last page: %s", body)
	}
}
