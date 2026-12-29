package web_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// expire ends a browser's web session on the server, as its time-out does.
func (b *browser) expire() {
	b.t.Helper()
	if _, err := b.a.pool.Exec(context.Background(), "DELETE FROM web_sessions"); err != nil {
		b.t.Fatal(err)
	}
}

// A form sent after the sign-in expired must not redirect to the identity
// provider: the page's form-action allows only this site, so browsers drop
// that navigation and the text with it. The answer is a page of this site
// that says nothing was sent, shows the text and leads back through the
// sign-in to the page the form was on.
func TestExpiredSignInKeepsTheText(t *testing.T) {
	a := newApp(t, options{})
	a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	alice := a.login("alice", "acme-devs")
	token := alice.csrf()
	alice.expire()

	s, loc, body := alice.post("/messages/x/delete",
		url.Values{"csrf": {token}, "kind": {"note"}, "body": {"my <long> answer"}, "return": {"/messages/x?before=9"}})
	if s != http.StatusUnauthorized || loc != "" {
		t.Fatalf("post after expiry: %d %q", s, loc)
	}
	for _, want := range []string{"Your sign-in expired", "Nothing was sent", "my &lt;long&gt; answer", "data-keep-draft",
		`href="/auth/login?return=` + url.QueryEscape("/messages/x?before=9") + `"`} {
		if !strings.Contains(body, want) {
			t.Errorf("expired page lacks %q: %s", want, body)
		}
	}
	// Without a return field, the form's own page is the way back.
	req, _ := http.NewRequest("POST", a.url+"/inbox/x/dismiss", strings.NewReader("csrf=x"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", a.url+"/responsibilities")
	resp, err := alice.stay.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("later after expiry: %d", resp.StatusCode)
	}
	// The page's own requests get a bare 401 that the page shows as a notice.
	req, _ = http.NewRequest("GET", a.url+"/presence?repo=acme/api", nil)
	req.Header.Set("HX-Request", "true")
	resp, err = alice.stay.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("HX-Redirect") != "" {
		t.Fatalf("poll after expiry: %d %v", resp.StatusCode, resp.Header)
	}
	// Pages still go to the sign-in and come back.
	if s, _, final := alice.get("/sessions"); s != http.StatusOK || final != "/sessions" {
		t.Fatalf("page after expiry: %d %s", s, final)
	}
}

// Links to rooms from before 0.18.0 lead to what took their place, without
// looking the room up: nobody learns from them whether there was one.
func TestOldRoomLinksRedirect(t *testing.T) {
	a := newApp(t, options{})
	mine, here := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	q := a.postAs(aliceDev, api.PostMessageRequest{SessionID: mine.ID, Scope: &here, Kind: api.KindQuestion, Body: "old question"})
	alice := a.login("alice", "acme-devs")
	stranger := a.login("frank", "newbies")
	location := func(b *browser, path string) string {
		t.Helper()
		req, _ := http.NewRequest("GET", a.url+path, nil)
		resp, err := b.stay.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMovedPermanently {
			t.Fatalf("%s: %d", path, resp.StatusCode)
		}
		return resp.Header.Get("Location")
	}
	room := "/rooms/" + q.RoomID
	for path, want := range map[string]string{
		"/rooms":                  "/responsibilities",
		room:                      "/responsibilities",
		room + "?before=9":        "/responsibilities",
		"/rooms/nonsense":         "/responsibilities",
		room + "?thread=" + q.ID:  "/messages/" + q.ID,
		room + "/threads/" + q.ID: "/messages/" + q.ID,
	} {
		if got := location(alice, path); got != want {
			t.Errorf("%s leads to %q, want %q", path, got, want)
		}
		if got := location(stranger, path); got != want {
			t.Errorf("a stranger's %s leads to %q, want %q", path, got, want)
		}
	}
	// A link with a message leads to it whoever asks; the page decides.
	if s, body, _ := stranger.get(room + "?thread=" + q.ID); s != http.StatusNotFound || strings.Contains(body, "old question") {
		t.Errorf("a stranger's old message link: %d", s)
	}
	if _, body, _ := alice.get(room + "?thread=" + q.ID); !strings.Contains(body, "old question") {
		t.Error("the old link does not open the thread")
	}
}

// Every page that says "not found" offers a way back.
func TestUnknownPageLinksBack(t *testing.T) {
	a := newApp(t, options{})
	alice := a.login("alice", "acme-devs")
	s, body, _ := alice.get("/nope")
	if s != http.StatusNotFound || !strings.Contains(body, `<a href="/">Back to Now</a>`) || !strings.Contains(body, `class="site-search"`) {
		t.Fatalf("unknown page: %d %s", s, body)
	}
}
