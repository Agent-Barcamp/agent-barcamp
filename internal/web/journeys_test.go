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
	_, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	alice := a.login("alice", "acme-devs")
	token := alice.csrf()
	alice.expire()

	s, loc, body := alice.post("/rooms/"+room.ID+"/messages",
		url.Values{"csrf": {token}, "kind": {"note"}, "body": {"my <long> answer"}, "return": {"/rooms/" + room.ID + "?thread=x"}})
	if s != http.StatusUnauthorized || loc != "" {
		t.Fatalf("post after expiry: %d %q", s, loc)
	}
	for _, want := range []string{"Your sign-in expired", "Nothing was sent", "my &lt;long&gt; answer", "data-keep-draft",
		`href="/auth/login?return=` + url.QueryEscape("/rooms/"+room.ID+"?thread=x") + `"`} {
		if !strings.Contains(body, want) {
			t.Errorf("expired page lacks %q: %s", want, body)
		}
	}
	// Without a return field, the form's own page is the way back.
	req, _ := http.NewRequest("POST", a.url+"/inbox/x/dismiss", strings.NewReader("csrf=x"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", a.url+"/rooms/"+room.ID)
	resp, err := alice.stay.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("later after expiry: %d", resp.StatusCode)
	}
	// The page's own requests get a bare 401 that the page shows as a notice.
	req, _ = http.NewRequest("GET", a.url+"/rooms/"+room.ID+"/presence", nil)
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
	if s, _, final := alice.get("/rooms/" + room.ID); s != http.StatusOK || final != "/rooms/"+room.ID {
		t.Fatalf("page after expiry: %d %s", s, final)
	}
}

// Thread pages before 0.6.0 had their own address; links to them still
// lead to the thread.
func TestOldThreadLinksRedirect(t *testing.T) {
	a := newApp(t, options{})
	_, room := a.register(aliceDev, "a1", "acme/api", "Rate limiter")
	q := a.postAs(aliceDev, api.PostMessageRequest{RoomID: room.ID, Kind: api.KindQuestion, Body: "old question"})
	alice := a.login("alice", "acme-devs")
	req, _ := http.NewRequest("GET", a.url+"/rooms/"+room.ID+"/threads/"+q.ID, nil)
	resp, err := alice.stay.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != "/rooms/"+room.ID+"?thread="+q.ID {
		t.Fatalf("old thread link: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if _, body, _ := alice.get("/rooms/" + room.ID + "/threads/" + q.ID); !strings.Contains(section(t, body, "thread-h"), "old question") {
		t.Fatal("the old link does not open the thread")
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
