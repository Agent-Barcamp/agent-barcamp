package web_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// A message of an agent session links to the session's turn it was
// posted in, which the session page marks; without such a turn the page
// marks none.
func TestMessageLinksToItsTurn(t *testing.T) {
	a := newApp(t, options{})
	const alice = "dev:alice:acme-devs"
	sess, room := a.repoRoom(alice, "a1", "acme/api")
	now := time.Now().UTC()
	req := api.UploadTurnRequest{Entries: []api.TranscriptEntry{
		{Key: "a", At: now.Add(-time.Minute), Role: "user", Content: "move the queue"},
		{Key: "b", At: now.Add(time.Minute), Role: "assistant", Content: "moved"},
	}}
	if s := a.apiAs(alice, "PUT", "/api/v1/sessions/"+sess.ID+"/turns/1", req, nil); s != http.StatusNoContent {
		t.Fatalf("upload: %d", s)
	}
	var m api.Message
	if s := a.apiAs(alice, "POST", "/api/v1/messages", api.PostMessageRequest{SessionID: sess.ID, RoomID: room.ID, Kind: api.KindNote, Body: "the queue moved"}, &m); s != http.StatusOK {
		t.Fatalf("post: %d", s)
	}
	bob := a.login("bob", "acme-devs")
	_, body, _ := bob.get("/rooms/" + room.ID)
	prefix := `href="/sessions/` + sess.ID + `?at=`
	i := strings.Index(body, prefix)
	if i < 0 {
		t.Fatalf("no link to the message's turn: %s", body)
	}
	link := body[i+len(`href="`):]
	link = strings.ReplaceAll(link[:strings.IndexByte(link, '"')], "&amp;", "&")
	_, body, _ = bob.get(link)
	if !strings.Contains(body, `id="turn-1" data-target`) {
		t.Fatalf("the linked turn is not marked: %s", body)
	}
	_, body, _ = bob.get("/sessions/" + sess.ID + "?at=" + url.QueryEscape(now.Add(time.Hour).Format(time.RFC3339Nano)))
	if strings.Contains(body, "data-target") || !strings.Contains(body, "move the queue") {
		t.Fatalf("a time outside the turns marks one: %s", body)
	}
}
