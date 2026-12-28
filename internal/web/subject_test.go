package web_test

import (
	"net/url"
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// The web UI, where "open" in a message's row leads, shows the subject as
// plain text wherever it draws the message, and nothing for one without.
func TestSubjectShown(t *testing.T) {
	a := newApp(t, options{})
	mine, room := a.repoRoom("dev:alice:acme-devs", "a1", "acme/api")
	peer, _ := a.repoRoom("dev:bob:acme-devs", "b1", "acme/api")
	alice := a.login("alice", "acme-devs")

	a.postAs(bobDev, api.PostMessageRequest{SessionID: peer.ID, Kind: api.KindNote, RoomID: room.ID, Body: "no gist"})
	_, body, _ := alice.get("/rooms/" + room.ID)
	if strings.Contains(body, `class="subject"`) {
		t.Errorf("a message without a subject got one: %s", body)
	}

	const subject = `**keep** <img src=x onerror=alert(1)>`
	const shown = `class="subject">**keep** &lt;img src=x onerror=alert(1)&gt;</`
	m := a.postAs(bobDev, api.PostMessageRequest{SessionID: peer.ID, Kind: api.KindQuestion, RoomID: room.ID,
		Mentions: []string{mine.ID}, Subject: subject, Body: "details"})
	for name, path := range map[string]string{
		"room":   "/rooms/" + room.ID,
		"thread": "/rooms/" + room.ID + "?thread=" + m.ID,
		"home":   "/",
	} {
		_, body, _ := alice.get(path)
		if !strings.Contains(body, shown) {
			t.Errorf("%s lacks the subject: %s", name, body)
		}
		if strings.Contains(body, "<img src=x") {
			t.Errorf("%s draws the subject as markup", name)
		}
	}
	// the card for the person and the feed of what just happened
	_, home, _ := alice.get("/")
	if n := strings.Count(home, shown); n != 2 {
		t.Errorf("home draws the subject %d times, want card and feed: %s", n, home)
	}

	// put aside, the question keeps its subject
	alice.post("/inbox/"+m.ID+"/dismiss", url.Values{"csrf": {alice.csrf()}})
	_, home, _ = alice.get("/")
	if !strings.Contains(home, `<strong class="subject">**keep** &lt;img`) || !strings.Contains(home, "Put aside (1)") {
		t.Errorf("put aside list lacks the subject: %s", home)
	}
}
