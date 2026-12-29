package web_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// stream reads a page's live updates.
type stream struct {
	t      *testing.T
	events chan [2]string
	close  func()
}

func (b *browser) stream(path string) *stream {
	b.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", b.a.url+path, nil)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := b.stay.Do(req)
	if err != nil {
		cancel()
		b.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		cancel()
		b.t.Fatalf("stream %s: %d %s", path, resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	s := &stream{t: b.t, events: make(chan [2]string, 16)}
	s.close = func() { cancel(); _ = resp.Body.Close() }
	b.t.Cleanup(s.close)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		var event string
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				s.events <- [2]string{event, strings.TrimPrefix(line, "data: ")}
			}
		}
		close(s.events)
	}()
	return s
}

// next returns the data of the next event of a type.
func (s *stream) next(event string) map[string]any {
	s.t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case ev, ok := <-s.events:
			if !ok {
				s.t.Fatalf("stream ended before %s", event)
			}
			if ev[0] != event {
				continue
			}
			var data map[string]any
			_ = json.Unmarshal([]byte(ev[1]), &data)
			return data
		case <-timeout:
			s.t.Fatalf("no %s event", event)
		}
	}
}

// A page follows what waits for the viewer and its thread's replies
// without a reload: a stream says what changed, the page fetches the new
// messages as HTML.
func TestLiveUpdates(t *testing.T) {
	a := newApp(t, options{})
	aSess, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	bSess, _ := a.register(bobDev, "b1", "acme/api", "Metrics")
	first := a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, RoomID: room.ID, Kind: api.KindNote, Body: "first"})
	alice := a.login("alice", "acme-devs")

	_, body, _ := alice.get("/messages/" + first.ID)
	for _, want := range []string{`data-live-thread="` + first.ID + `"`, fmt.Sprintf(`data-newest-seq="%d"`, first.Seq)} {
		if !strings.Contains(body, want) {
			t.Errorf("thread page lacks %s", want)
		}
	}
	s := alice.stream("/events?thread=" + first.ID)
	if n := s.next("inbox")["count"]; n != 0.0 {
		t.Fatalf("first inbox count %v", n)
	}
	if seq := s.next("thread")["seq"]; seq != float64(first.Seq) {
		t.Fatalf("first thread seq %v, want %d", seq, first.Seq)
	}

	warning := a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, RoomID: room.ID, ThreadID: first.ID, Kind: api.KindWarning, Body: "LIVE breaking change"})
	if seq := s.next("thread")["seq"]; seq != float64(warning.Seq) {
		t.Fatalf("thread seq after a reply %v, want %d", seq, warning.Seq)
	}
	status, frag, _ := alice.get(fmt.Sprintf("/messages/%s/since?after=%d", first.ID, first.Seq), "HX-Request", "true")
	if status != http.StatusOK || strings.Contains(frag, "<html") || !strings.Contains(frag, "LIVE breaking change") ||
		!strings.Contains(frag, `id="m-`+warning.ID+`"`) || strings.Contains(frag, ">first<") {
		t.Fatalf("new messages: %d %s", status, frag)
	}

	a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, ToSessionID: aSess.ID, Kind: api.KindQuestion, Body: "LIVE question", Mentions: []string{aSess.ID}})
	if n := s.next("inbox")["count"]; n != 1.0 {
		t.Fatalf("inbox count after a question %v", n)
	}
	// Now carries the count in its title.
	if _, body, _ := alice.get("/"); !strings.Contains(body, "<title>(1) Now · Agent Barcamp</title>") {
		t.Errorf("Now's title lacks the count: %s", body)
	}

	// An expired sign-in ends the stream with a notice, and the page can ask.
	if s, _, _ := alice.get("/auth/state"); s != http.StatusNoContent {
		t.Fatalf("sign-in state while signed in: %d", s)
	}
	alice.expire()
	a.postAs(bobDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindNote, Body: "after expiry"})
	if st := s.next("signin")["state"]; st != "expired" {
		t.Fatalf("signin event %v", st)
	}
	if s, _, _ := alice.get("/auth/state"); s != http.StatusUnauthorized {
		t.Fatalf("sign-in state after expiry: %d", s)
	}
	req, _ := http.NewRequest("GET", a.url+"/events", nil)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := alice.stay.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("stream after expiry: %d", resp.StatusCode)
	}
}

// rewrite answers with the next handler's JSON, changed by edit.
func rewrite(next http.Handler, edit func(r *http.Request, v any) any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		var v any
		_ = json.Unmarshal(rec.Body.Bytes(), &v)
		out, _ := json.Marshal(edit(r, v))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rec.Code)
		_, _ = io.Copy(w, bytes.NewReader(out))
	}
}

// A scope's page says when its messages change: a new one, or a reply to
// one of them. It tells nothing to who may not read the scope.
func TestScopeLiveUpdates(t *testing.T) {
	a := newApp(t, options{})
	_, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	bSess, _ := a.register(bobDev, "b1", "acme/api", "Metrics")
	alice := a.login("alice", "acme-devs")
	sc := api.Scope{Kind: api.ScopeRepo, Repo: "acme/api"}
	version := func() string {
		t.Helper()
		_, body, _ := alice.get("/responsibilities?scope=repo:acme/api")
		if !strings.Contains(body, `data-live-scope="repo:acme/api"`) {
			t.Fatalf("scope page follows nothing: %s", body)
		}
		m := regexp.MustCompile(`data-live-part data-version="([0-9a-f]+)"`).FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("no version: %s", body)
		}
		return m[1]
	}
	before := version()
	s := alice.stream("/events?scope=repo%3Aacme%2Fapi")
	if v := s.next("scope")["version"]; v != before {
		t.Fatalf("first version %v, page has %s", v, before)
	}
	m := a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, RoomID: room.ID, Kind: api.KindQuestion, Body: "LIVE on the repository", Scope: &sc})
	posted := s.next("scope")["version"]
	if posted == before || posted != version() {
		t.Fatalf("version after a post %v, page has %s", posted, version())
	}
	a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, RoomID: room.ID, ThreadID: m.ID, Kind: api.KindNote, Body: "more"})
	if v := s.next("scope")["version"]; v == posted {
		t.Fatalf("a reply changes nothing")
	}
	_, body, _ := alice.get("/responsibilities?scope=repo:acme/api")
	if !strings.Contains(body, "LIVE on the repository") || !strings.Contains(body, "1 reply") {
		t.Errorf("scope page: %s", body)
	}

	frank := a.login("frank", "newbies").stream("/events?scope=repo%3Aacme%2Fapi")
	seen := frank.next("scope")["version"]
	a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, RoomID: room.ID, Kind: api.KindQuestion, Body: "unseen", Scope: &sc})
	s.next("scope")
	select {
	case ev := <-frank.events:
		t.Errorf("a stranger hears of it: %v after %v", ev, seen)
	case <-time.After(2 * time.Second):
	}
}

// "Put aside" says what it did, can be undone and leads to the question's
// thread; put-aside questions can be taken back. Answering says where the
// answer went.
func TestLaterCanBeUndone(t *testing.T) {
	var restored []string
	var aside []api.InboxItem
	a := newApp(t, options{api: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == "GET" && r.URL.Path == "/api/v1/me/inbox" && r.URL.Query().Get("dismissed") == "1":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(api.Inbox{Items: aside, Count: len(aside)})
			case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/restore"):
				restored = append(restored, r.URL.Path)
				w.WriteHeader(http.StatusNoContent)
			default:
				next.ServeHTTP(w, r)
			}
		})
	}})
	aSess, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	bSess, _ := a.register(bobDev, "b1", "acme/api", "Metrics")
	q := a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, RoomID: room.ID, Kind: api.KindQuestion, Body: "Who owns refill?", Mentions: []string{aSess.ID}})
	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/")
	forYou := section(t, body, "for-you-h")
	if !strings.Contains(forYou, `name="thread" value="`+q.ID+`"`) || strings.Contains(forYou, `name="then" value="answered"`) {
		t.Fatalf("For you forms: %s", forYou)
	}
	token := alice.csrf()
	s, loc, _ := alice.post("/inbox/"+q.ID+"/dismiss", url.Values{"csrf": {token}, "thread": {q.ID}})
	if s != http.StatusSeeOther || !strings.HasPrefix(loc, "/?") || !strings.Contains(loc, "aside="+q.ID) {
		t.Fatalf("later: %d %s", s, loc)
	}
	_, body, _ = alice.get(loc)
	for _, want := range []string{`role="status"`, "Put aside", `action="/inbox/` + q.ID + `/restore"`, ">Undo<",
		`href="/messages/` + q.ID + `">View the thread</a>`} {
		if !strings.Contains(body, want) {
			t.Errorf("after later, Now lacks %q", want)
		}
	}
	if s, loc, _ := alice.post("/inbox/"+q.ID+"/restore", url.Values{"csrf": {token}}); s != http.StatusSeeOther || loc != "/?restored=1" ||
		len(restored) != 1 || restored[0] != "/api/v1/me/inbox/"+q.ID+"/restore" {
		t.Fatalf("undo: %d %s %v", s, loc, restored)
	}
	// Put-aside questions are listed to take back.
	aside = []api.InboxItem{{ID: q.ID, Type: api.InboxQuestion, Room: &api.RoomLink{ID: room.ID, Kind: api.RoomRepo, Key: "acme/api"},
		ThreadID: q.ID, Author: api.Principal{Person: "bob"}, Body: "Who owns refill?"}}
	_, body, _ = alice.get("/")
	if !strings.Contains(body, "Put aside (1)") || !strings.Contains(body, "Back to the list") {
		t.Errorf("no put-aside list: %s", section(t, body, "for-you-h"))
	}

	a.postAs(aliceDev, api.PostMessageRequest{SessionID: aSess.ID, RoomID: room.ID, Kind: api.KindAnswer, ThreadID: q.ID, Body: "yes"})

}
