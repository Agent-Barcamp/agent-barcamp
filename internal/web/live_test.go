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

// A page follows what waits for the viewer and its room's messages
// without a reload: a stream says what changed, the page fetches the new
// messages as HTML.
func TestLiveUpdates(t *testing.T) {
	a := newApp(t, options{})
	aSess, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	bSess, _ := a.register(bobDev, "b1", "acme/api", "Metrics")
	first := a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, RoomID: room.ID, Kind: api.KindNote, Body: "first"})
	alice := a.login("alice", "acme-devs")

	_, body, _ := alice.get("/rooms/" + room.ID)
	for _, want := range []string{`data-live-room="` + room.ID + `"`, fmt.Sprintf(`data-newest-seq="%d"`, first.Seq)} {
		if !strings.Contains(body, want) {
			t.Errorf("room page lacks %s", want)
		}
	}
	s := alice.stream("/events?room=" + room.ID)
	if n := s.next("inbox")["count"]; n != 0.0 {
		t.Fatalf("first inbox count %v", n)
	}
	if seq := s.next("room")["seq"]; seq != float64(first.Seq) {
		t.Fatalf("first room seq %v, want %d", seq, first.Seq)
	}

	warning := a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, RoomID: room.ID, Kind: api.KindWarning, Body: "LIVE breaking change"})
	if seq := s.next("room")["seq"]; seq != float64(warning.Seq) {
		t.Fatalf("room seq after a post %v, want %d", seq, warning.Seq)
	}
	status, frag, _ := alice.get(fmt.Sprintf("/rooms/%s/since?after=%d", room.ID, first.Seq), "HX-Request", "true")
	if status != http.StatusOK || strings.Contains(frag, "<html") || !strings.Contains(frag, "LIVE breaking change") ||
		!strings.Contains(frag, `id="m-`+warning.ID+`"`) || strings.Contains(frag, ">first<") {
		t.Fatalf("new messages: %d %s", status, frag)
	}

	a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, ToSessionID: aSess.ID, Kind: api.KindQuestion, Body: "LIVE question", Mentions: []string{"alice"}})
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

// The room list puts the rooms the viewer works in first and counts
// unread messages only there; a filter finds a room among many. The
// server answers every room by default, so the page asks for the
// viewer's rooms by name.
func TestRoomsGroupedByJoined(t *testing.T) {
	a := newApp(t, options{})
	_, mine := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	_, other := a.register(bobDev, "b1", "acme/web", "Web")
	a.postAs(bobDev, api.PostMessageRequest{RoomID: mine.ID, Kind: api.KindNote, Body: "one"})
	a.postAs(bobDev, api.PostMessageRequest{RoomID: other.ID, Kind: api.KindNote, Body: "two"})
	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/rooms")
	yours, others := section(t, body, "mine-h"), section(t, body, "others-h")
	if !strings.Contains(yours, "/rooms/"+mine.ID) || strings.Contains(yours, "/rooms/"+other.ID) || !strings.Contains(yours, `class="unread"`) {
		t.Errorf("your rooms: %s", yours)
	}
	if !strings.Contains(others, "/rooms/"+other.ID) || strings.Contains(others, `class="unread"`) {
		t.Errorf("other rooms: %s", others)
	}
	if !strings.Contains(body, `data-room-filter`) {
		t.Error("no room filter")
	}
	_, body, _ = alice.get("/rooms?q=web")
	if strings.Contains(body, "/rooms/"+mine.ID+"#") || !strings.Contains(body, "/rooms/"+other.ID) {
		t.Errorf("filtered room list: %s", body)
	}
	// Around the fire on Now still shows every room with someone there.
	_, body, _ = alice.get("/")
	if !strings.Contains(section(t, body, "fire-h"), `href="/?room=`+other.ID+`"`) {
		t.Errorf("Now's fire misses other rooms: %s", section(t, body, "fire-h"))
	}

	// A server before room scopes answers every room to both and marks
	// none joined: the list stays one list with every unread count.
	b := newApp(t, options{api: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" && r.URL.Path == "/api/v1/rooms" {
				q := r.URL.Query()
				q.Set("scope", "all")
				r.URL.RawQuery = q.Encode()
				rewrite(next, func(_ *http.Request, v any) any {
					for _, room := range v.([]any) {
						delete(room.(map[string]any), "joined")
					}
					return v
				})(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}})
	_, r1 := b.register(aliceDev, "a1", "acme/api", "Rate limiter")
	_, r2 := b.register(bobDev, "b1", "acme/web", "Web")
	b.postAs(bobDev, api.PostMessageRequest{RoomID: r2.ID, Kind: api.KindNote, Body: "two"})
	_, body, _ = b.login("alice", "acme-devs").get("/rooms")
	if strings.Contains(body, "Your rooms") || !strings.Contains(body, "/rooms/"+r1.ID) || !strings.Contains(body, `class="unread"`) {
		t.Errorf("ungrouped room list: %s", body)
	}
}

// "Put aside" says what it did, can be undone and leads to the question's
// room; put-aside questions can be taken back. Answering says where the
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
	_, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	bSess, _ := a.register(bobDev, "b1", "acme/api", "Metrics")
	q := a.postAs(bobDev, api.PostMessageRequest{SessionID: bSess.ID, RoomID: room.ID, Kind: api.KindQuestion, Body: "Who owns refill?", Mentions: []string{"alice"}})
	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/")
	forYou := section(t, body, "for-you-h")
	if !strings.Contains(forYou, `name="in" value="`+room.ID+`"`) || !strings.Contains(forYou, `name="then" value="answered"`) {
		t.Fatalf("For you forms: %s", forYou)
	}
	token := alice.csrf()
	s, loc, _ := alice.post("/inbox/"+q.ID+"/dismiss", url.Values{"csrf": {token}, "in": {room.ID}, "thread": {q.ID}})
	if s != http.StatusSeeOther || !strings.HasPrefix(loc, "/?") || !strings.Contains(loc, "aside="+q.ID) {
		t.Fatalf("later: %d %s", s, loc)
	}
	_, body, _ = alice.get(loc)
	for _, want := range []string{`role="status"`, "Put aside", `action="/inbox/` + q.ID + `/restore"`, ">Undo<",
		`href="/rooms/` + room.ID + `?thread=` + q.ID + `"`, "View in #acme/api"} {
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

	// Answering says where the answer went.
	s, loc, _ = alice.post("/rooms/"+room.ID+"/messages", url.Values{"csrf": {token}, "kind": {"answer"}, "thread": {q.ID},
		"body": {"yes"}, "return": {"/"}, "then": {"answered"}})
	if s != http.StatusSeeOther || !strings.Contains(loc, "answered=") {
		t.Fatalf("answer: %d %s", s, loc)
	}
	if _, body, _ := alice.get(loc); !strings.Contains(body, "Your answer is posted") {
		t.Errorf("after answering: %s", body)
	}
}
