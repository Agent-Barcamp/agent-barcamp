package web_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// The session page lists what the session is responsible for, and a
// message says what it is about.
func TestResponsibilitiesAndScopeShown(t *testing.T) {
	a := newApp(t, options{})
	mine, room := a.repoRoom("dev:alice:acme-devs", "a1", "acme/api")
	a.repoRoom("dev:bob:acme-devs", "b1", "acme/api")
	scope := api.Scope{Kind: api.ScopePath, Repo: "acme/api", Key: "ci/<b>x"}
	if s := a.apiAs("dev:alice:acme-devs", "POST", "/api/v1/sessions/"+mine.ID+"/responsibilities",
		api.DeclareRequest{Kind: api.Claims, Scopes: []api.Scope{scope}, Term: api.Term{WhileSession: true}}, nil); s != http.StatusOK {
		t.Fatalf("declare: %d", s)
	}
	b := a.login("alice", "acme-devs")
	_, body, _ := b.get("/sessions/" + mine.ID)
	if !strings.Contains(body, "claims <code>ci/&lt;b&gt;x</code>") {
		t.Errorf("the session page lacks the claim: %s", body)
	}
	a.postAs("dev:alice:acme-devs", api.PostMessageRequest{SessionID: mine.ID, Kind: api.KindNote, RoomID: room.ID, Body: "careful", Scope: &scope})
	_, body, _ = b.get("/rooms/" + room.ID)
	if !strings.Contains(body, "about <code>ci/&lt;b&gt;x</code>") {
		t.Errorf("the message lacks its scope: %s", body)
	}
}
