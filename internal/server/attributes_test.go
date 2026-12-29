package server

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

func attrNames(attrs []api.Attribute) []string {
	var out []string
	for _, a := range attrs {
		out = append(out, a.Name+"="+a.Value)
	}
	return out
}

func TestRegisterWithAttributes(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	var res api.RegisterSessionResponse
	alice.must(http.StatusOK, "POST", "/api/v1/sessions", api.RegisterSessionRequest{
		Harness: api.HarnessClaudeCode, HarnessSessionID: "h1", Repo: "acme/api",
		Attributes: []api.Attribute{
			{Name: "ticket", Label: "Ticket", Value: "PROJ-1"},
			{Name: "note", Value: "secret plan", Visibility: api.VisibleToOwner},
			{Name: "empty", Value: " "},
		},
	}, &res)
	if got := attrNames(res.Session.Attributes); !slices.Equal(got, []string{"ticket=PROJ-1", "note=secret plan"}) {
		t.Fatalf("attributes %v", got)
	}
	// Others see only the attributes visible to readers, in every view.
	bob := r.client(t, "dev:bob:acme-devs")
	var sess api.Session
	bob.must(http.StatusOK, "GET", "/api/v1/sessions/"+res.Session.ID, nil, &sess)
	if got := attrNames(sess.Attributes); !slices.Equal(got, []string{"ticket=PROJ-1"}) {
		t.Errorf("bob's view %v", got)
	}
	alice.must(http.StatusOK, "GET", "/api/v1/sessions/"+res.Session.ID, nil, &sess)
	if len(sess.Attributes) != 2 {
		t.Errorf("owner's view %v", attrNames(sess.Attributes))
	}
	settle(r)
	var presence []api.Presence
	bob.must(http.StatusOK, "GET", "/api/v1/presence?repo=acme/api", nil, &presence)
	if len(presence) != 1 || len(presence[0].Session.Attributes) != 1 {
		t.Errorf("presence %+v", presence)
	}
	var list []api.Session
	bob.must(http.StatusOK, "GET", "/api/v1/sessions?attribute=ticket=PROJ-1", nil, &list)
	if len(list) != 1 || len(list[0].Attributes) != 1 {
		t.Errorf("list by ticket %+v", list)
	}
	bob.must(http.StatusOK, "GET", "/api/v1/sessions?attribute=note=secret+plan", nil, &list)
	if len(list) != 0 {
		t.Errorf("an owner-only value matched for bob %+v", list)
	}
	alice.must(http.StatusOK, "GET", "/api/v1/sessions?attribute=note=secret+plan", nil, &list)
	if len(list) != 1 {
		t.Errorf("an owner-only value did not match for its owner %+v", list)
	}
	bob.must(http.StatusBadRequest, "GET", "/api/v1/sessions?attribute=ticket", nil, nil)
	bob.must(http.StatusBadRequest, "GET", "/api/v1/search?q=x&attribute=Bad=x", nil, nil)

	// Invalid attributes are refused; a private session keeps no
	// transcript-derived ones.
	alice.must(http.StatusBadRequest, "POST", "/api/v1/sessions", api.RegisterSessionRequest{
		Harness: api.HarnessCodex, HarnessSessionID: "h2", Attributes: []api.Attribute{{Name: "Bad", Value: "x"}}}, nil)
	private := true
	working := []api.Attribute{{Name: "ticket", Value: "PROJ-1"}, {Name: "working_on", Value: "login", Transcript: true}}
	alice.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+res.Session.ID, api.UpdateSessionRequest{Private: &private, Attributes: &working}, &sess)
	if got := attrNames(sess.Attributes); !slices.Equal(got, []string{"ticket=PROJ-1"}) {
		t.Errorf("private session %v", got)
	}
	alice.must(http.StatusBadRequest, "PATCH", "/api/v1/sessions/"+res.Session.ID, api.UpdateSessionRequest{
		Attributes: &[]api.Attribute{{Name: "a", Value: "1"}, {Name: "a", Value: "2"}}}, nil)
}

func TestSessionConfigPublished(t *testing.T) {
	cfg := api.SessionConfig{
		Attributes: []api.AttributeSpec{{Name: "ticket", Label: "Ticket", Source: api.AttributeSource{Type: api.SourceBranchRegex, Pattern: `[A-Z]+-\d+`}}},
	}
	r := newClusterWith(t, 1, nil, func(d *Deps) { d.SessionConfig = cfg })[0]
	var got api.SessionConfig
	r.client(t, "dev:alice").must(http.StatusOK, "GET", "/api/v1/session-config", nil, &got)
	if len(got.Attributes) != 1 || got.Attributes[0].Source.Pattern != `[A-Z]+-\d+` {
		t.Fatalf("published %+v", got)
	}
	r.client(t, "").must(http.StatusUnauthorized, "GET", "/api/v1/session-config", nil, nil)
}

func TestLoadSessionConfig(t *testing.T) {
	dir := t.TempDir()
	load := func(body string) (api.SessionConfig, error) {
		p := filepath.Join(dir, "session.json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		c := Config{SessionConfig: p}
		return c.LoadSessionConfig()
	}
	if got, err := (&Config{}).LoadSessionConfig(); err != nil || got.Attributes != nil {
		t.Fatalf("none: %+v %v", got, err)
	}
	got, err := load(`{"attributes": [{"name": "branch", "source": {"type": "git_branch"}}]}`)
	if err != nil || len(got.Attributes) != 1 {
		t.Fatalf("loaded %+v %v", got, err)
	}
	// The server must never make a helper run a command or read a
	// variable or file: such sources are refused when the server starts.
	for _, body := range []string{
		`{"attributes": [{"name": "x", "source": {"type": "command", "command": ["id"]}}]}`,
		`{"attributes": [{"name": "x", "source": {"type": "env", "var": "HOME"}}]}`,
		`{"attributes": [{"name": "x", "source": {"type": "git_config", "key": "user.email"}}]}`,
		`{"attributes": [{"name": "x", "source": {"type": "git_branch", "command": ["id"]}}]}`,
	} {
		if _, err := load(body); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}

// A message's author and a search hit carry the session's ticket
// as their own field, unless only the owner may see it.
func TestAuthorsCarryTheTicket(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice, bob := r.client(t, "dev:alice:acme-devs"), r.client(t, "dev:bob:acme-devs")
	for _, c := range []struct {
		harnessID  string
		visibility api.AttributeVisibility
		want       string
	}{
		{"shown", api.VisibleToReaders, "PROJ-1"},
		{"hidden", api.VisibleToOwner, ""},
	} {
		var res api.RegisterSessionResponse
		alice.must(http.StatusOK, "POST", "/api/v1/sessions", api.RegisterSessionRequest{
			Harness: api.HarnessClaudeCode, HarnessSessionID: c.harnessID, Repo: "acme/api",
			Attributes: []api.Attribute{{Name: "ticket", Value: "PROJ-1", Visibility: c.visibility}},
		}, &res)
		m := alice.post(api.PostMessageRequest{SessionID: res.Session.ID, Scope: new(repoScope("acme/api")), Kind: api.KindNote, Body: "hello " + c.harnessID})
		if m.Author.Ticket != c.want {
			t.Errorf("%s: posted author ticket %q, want %q", c.harnessID, m.Author.Ticket, c.want)
		}
		var lookup api.MessageLookup
		bob.must(http.StatusOK, "GET", "/api/v1/messages/"+m.ID, nil, &lookup)
		if lookup.Author.Ticket != c.want {
			t.Errorf("%s: author ticket %q, want %q", c.harnessID, lookup.Author.Ticket, c.want)
		}
		var hits []api.SearchHit
		bob.must(http.StatusOK, "GET", "/api/v1/search?q=hello+"+c.harnessID, nil, &hits)
		if len(hits) == 0 {
			t.Fatalf("%s: no search hit", c.harnessID)
		}
		for _, h := range hits {
			if h.SessionID == res.Session.ID && h.Owner.Ticket != c.want {
				t.Errorf("%s: search hit ticket %q, want %q", c.harnessID, h.Owner.Ticket, c.want)
			}
		}
	}
}
