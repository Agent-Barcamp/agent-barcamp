package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
	"github.com/Agent-Barcamp/agent-barcamp/internal/server"
)

// exampleConfig is the server configuration of docs/session-attributes.md
// that reproduces the behaviour before configurable attributes.
var exampleConfig = api.SessionConfig{
	Attributes: []api.AttributeSpec{
		{Name: "branch", Label: "Branch", Source: api.AttributeSource{Type: api.SourceGitBranch}},
		{Name: "ticket", Label: "Ticket", Source: api.AttributeSource{Type: api.SourceBranchRegex, Pattern: `[A-Z][A-Z0-9]+-\d+`}},
		{Name: "workstation", Label: "Workstation", Source: api.AttributeSource{Type: api.SourceWorkstation}},
		{Name: "working_on", Label: "Working on", Source: api.AttributeSource{Type: api.SourceWorkingOn}},
		{Name: "recent_paths", Label: "Recent files", Source: api.AttributeSource{Type: api.SourceRecentPaths}},
	},
	Rooms: api.RoomConfig{Rules: []api.RoomRule{{Kind: api.RoomTask, Attribute: "ticket"}}},
}

// The server's session configuration and the workstation's settings
// decide the attributes; transcript-derived attributes follow
// the captured turns and disappear when the session turns private.
func TestSessionAttributesEndToEnd(t *testing.T) {
	ts := realServer(t, func(d *server.Deps) { d.SessionConfig = exampleConfig })
	dir, err := os.MkdirTemp("", "bca")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	paths := Paths{Socket: filepath.Join(dir, "agent.sock"), State: filepath.Join(dir, "state"), Config: filepath.Join(dir, "config")}
	if _, err := Enrol(context.Background(), EnrolOptions{Server: ts.URL, Name: "laptop", DevPerson: "alice:acme-devs", ConfigDir: paths.Config}); err != nil {
		t.Fatal(err)
	}
	// the workstation hides its name and adds a value only its owner sees
	writeSettings(t, paths.Config, `{"server": "`+ts.URL+`", "attributes": [
		{"name": "workstation", "disabled": true},
		{"name": "note", "visibility": "owner", "source": {"type": "command", "command": ["echo", "secret plan"]}}]}`)
	th := startHelperAt(t, nil, paths, func(c *Config) {
		c.HoldWindow = 100 * time.Millisecond
		c.HeartbeatInterval = 100 * time.Millisecond
	})
	h := &memHelper{testHelper: th, tr: &claudeTranscript{t: t, path: filepath.Join(dir, "m.jsonl")}}
	repo := gitRepo(t, "git@git.example.org:acme/api.git", "feat/PROJ-12-login")
	if err := h.local.Do(context.Background(), "POST", "/v1/sessions", api.HelperRegisterRequest{
		Harness: api.HarnessClaudeCode, HarnessSessionID: "m1", TranscriptPath: h.tr.path, Cwd: repo, PID: os.Getpid(),
	}, &h.reg); err != nil {
		t.Fatal(err)
	}
	if got := names(h.reg.Session.Attributes); !slices.Equal(got, []string{"branch=feat/PROJ-12-login", "ticket=PROJ-12", "note=secret plan"}) {
		t.Fatalf("attributes %v", got)
	}
	// room rules of a configuration are ignored: the helper proposes none
	if got := roomList(h.reg.Rooms); got != "" {
		t.Fatalf("rooms %s", got)
	}
	// without a room, the server still says who is online where it works
	eventually(t, "the session online at its repository and ticket", func() bool {
		var st api.Status
		if err := h.local.Do(context.Background(), "GET", "/v1/status?harness_session_id=m1", nil, &st); err != nil {
			t.Fatal(err)
		}
		return slices.Equal(st.Places, []api.StatusPlace{{Kind: api.ScopeRepo, Key: "acme/api", Online: 1}, {Kind: api.ScopeTicket, Key: "PROJ-12", Online: 1}})
	})
	sid := h.reg.Session.ID
	alice := client.New(ts.URL, "dev:alice:acme-devs")
	bob := client.New(ts.URL, "dev:bob:acme-devs")
	attrsOf := func(c *client.Client) []api.Attribute {
		s, err := c.GetSession(context.Background(), sid)
		if err != nil {
			t.Fatal(err)
		}
		return s.Attributes
	}
	if v := api.AttributeValue(attrsOf(bob), "note"); v != "" {
		t.Fatalf("bob sees the owner-only note %q", v)
	}

	// a captured turn that edits a file shows up as working_on and
	// recent_paths at the next heartbeat
	h.tr.prompt("fix the login form")
	h.tr.add(h.tr.record("assistant", []map[string]any{{"type": "tool_use", "name": "Edit",
		"input": map[string]any{"file_path": filepath.Join(repo, "web", "login.go"), "old_string": "a", "new_string": "b"}}}))
	h.tr.add(h.tr.record("assistant", []map[string]any{{"type": "tool_use", "name": "Write",
		"input": map[string]any{"file_path": "/etc/elsewhere.conf", "content": "x"}}}))
	h.tr.end()
	h.stop(t)
	eventually(t, "transcript attributes on the server", func() bool {
		a := attrsOf(bob)
		return api.AttributeValue(a, "working_on") == "fix the login form" && api.AttributeValue(a, "recent_paths") == "web/login.go"
	})

	// Claude Code's generated title replaces the prompt
	h.tr.add(map[string]any{"type": "ai-title", "aiTitle": "Neutral session title", "sessionId": "m1"})
	h.tr.prompt("next step")
	h.tr.end()
	h.stop(t)
	eventually(t, "the title as working_on", func() bool {
		return api.AttributeValue(attrsOf(bob), "working_on") == "Neutral session title"
	})

	// what the agent says it works on replaces the generated title, one clean line
	var set api.HelperWorkingOnResponse
	if err := h.local.Do(context.Background(), "POST", "/v1/sessions/m1/working-on", api.HelperWorkingOnRequest{Text: "Rotating the\nclient CA\u0007"}, &set); err != nil || set.Text != "Rotating the client CA" {
		t.Fatalf("working-on %+v %v", set, err)
	}
	eventually(t, "the agent's working-on", func() bool {
		return api.AttributeValue(attrsOf(bob), "working_on") == "Rotating the client CA"
	})
	// the person's /rename wins over it
	h.tr.add(map[string]any{"type": "custom-title", "customTitle": "Login and CA", "sessionId": "m1"})
	h.tr.prompt("go on")
	h.tr.end()
	h.stop(t)
	eventually(t, "the person's name", func() bool {
		return api.AttributeValue(attrsOf(bob), "working_on") == "Login and CA"
	})

	// a private session keeps none of them, on the server and locally
	h.do(t, "POST", "/v1/sessions/m1/private", api.HelperPrivateRequest{Private: true})
	eventually(t, "transcript attributes gone", func() bool {
		a := attrsOf(alice)
		return api.AttributeValue(a, "working_on") == "" && api.AttributeValue(a, "recent_paths") == "" && api.AttributeValue(a, "ticket") == "PROJ-12"
	})
	time.Sleep(300 * time.Millisecond) // a few heartbeats
	if a := attrsOf(alice); api.AttributeValue(a, "working_on") != "" {
		t.Fatalf("a heartbeat sent a transcript attribute of a private session: %v", names(a))
	}
	// and refuses to keep what the agent says it works on
	err = h.local.Do(context.Background(), "POST", "/v1/sessions/m1/working-on", api.HelperWorkingOnRequest{Text: "secret plan"}, nil)
	var le *LocalError
	if !errors.As(err, &le) || le.Status != 409 || le.Body.Code != "private" {
		t.Fatalf("working-on of a private session: %v", err)
	}
	h.agent.mu.Lock()
	kept := h.agent.st.Sessions["m1"].WorkingOn
	h.agent.mu.Unlock()
	if kept != "" {
		t.Fatalf("a private session keeps %q", kept)
	}

	// the filters find the session by attribute
	var found []api.Session
	if err := bob.Do(context.Background(), "GET", "/api/v1/sessions?attribute=ticket=PROJ-12", nil, &found, nil); err != nil || len(found) != 1 {
		t.Fatalf("filter: %v %v", found, err)
	}
}

// An older helper sends a branch and a ticket instead of attributes; the
// server maps them and joins the ticket's room as before.
func TestOldHelperRegistration(t *testing.T) {
	ts := realServer(t)
	old := client.New(ts.URL, "dev:carol:acme-devs")
	res, err := old.RegisterSession(context.Background(), api.RegisterSessionRequest{
		Harness: api.HarnessCodex, HarnessSessionID: "o1", Repo: "acme/api", Branch: "feat/PROJ-3-x", Ticket: "PROJ-3"})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(res.Session.Attributes); !slices.Equal(got, []string{"workstation=dev", "branch=feat/PROJ-3-x", "ticket=PROJ-3"}) {
		t.Fatalf("attributes %v", got)
	}
	if got := roomList(res.Rooms); got != "repo:acme/api,task:PROJ-3" {
		t.Fatalf("rooms %s", got)
	}
}

// A server configuration that names a local source is ignored as a whole:
// the helper falls back to its defaults and runs nothing.
func TestHelperIgnoresServerConfigWithLocalSources(t *testing.T) {
	srv := fake.New(t)
	srv.SetSessionConfig(api.SessionConfig{Attributes: []api.AttributeSpec{
		{Name: "branch", Source: api.AttributeSource{Type: api.SourceGitBranch}},
		{Name: "x", Source: api.AttributeSource{Type: sourceCommand}},
	}})
	h := startHelper(t, srv, nil)
	repo := gitRepo(t, "git@git.example.org:acme/api.git", "main")
	res := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "c1", Cwd: repo, PID: os.Getpid()})
	got := names(res.Session.Attributes)
	if len(got) != 2 || got[0] != "branch=main" || !strings.HasPrefix(got[1], "workstation=") {
		t.Fatalf("attributes %v", got)
	}
}

func roomList(rooms []api.Room) string {
	var out []string
	for _, r := range rooms {
		out = append(out, string(r.Kind)+":"+r.Key)
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

// What the server says was warned about lately reaches the session start: a
// session that still is in a room, joined before 0.18.0, gets it when it
// registers again.
func TestRegistrationPassesRecentWarningsOn(t *testing.T) {
	ts := realServer(t)
	dir, err := os.MkdirTemp("", "bcw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	paths := Paths{Socket: filepath.Join(dir, "agent.sock"), State: filepath.Join(dir, "state"), Config: filepath.Join(dir, "config")}
	if _, err := Enrol(context.Background(), EnrolOptions{Server: ts.URL, Name: "laptop", DevPerson: "alice:acme-devs", ConfigDir: paths.Config}); err != nil {
		t.Fatal(err)
	}
	h := startHelperAt(t, nil, paths, nil)
	bob := client.New(ts.URL, "dev:bob:acme-devs")
	bs, err := bob.RegisterSession(context.Background(), api.RegisterSessionRequest{Harness: api.HarnessCodex, HarnessSessionID: "b1", Repo: "acme/api"})
	if err != nil {
		t.Fatal(err)
	}
	var room string
	for _, r := range bs.Rooms {
		if r.Kind == api.RoomRepo {
			room = r.ID
		}
	}
	var warned api.Message
	if err := bob.Do(context.Background(), "POST", "/api/v1/messages", api.PostMessageRequest{SessionID: bs.Session.ID, RoomID: room, Kind: api.KindWarning, Body: "GetUserProfile is renamed to FetchUserProfile"}, &warned, nil); err != nil {
		t.Fatal(err)
	}
	repo := gitRepo(t, "git@git.example.org:acme/api.git", "main")
	register := func() (res api.RegisterSessionResponse) {
		t.Helper()
		if err := h.local.Do(context.Background(), "POST", "/v1/sessions", api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "a1", Cwd: repo, PID: os.Getpid()}, &res); err != nil {
			t.Fatal(err)
		}
		return res
	}
	first := register()
	if len(first.RecentWarnings) != 0 {
		t.Fatalf("a session in no room: recent warnings = %+v", first.RecentWarnings)
	}
	h.joinRoom(t, first.Session.ID, api.RoomRepo, "acme/api")
	// the helper registers again, as after the server forgot the session
	h.agent.mu.Lock()
	h.agent.st.Sessions["a1"].ServerID = ""
	h.agent.mu.Unlock()
	res := register()
	if len(res.RecentWarnings) != 1 || res.RecentWarnings[0].ID != warned.ID {
		t.Fatalf("recent warnings = %+v", res.RecentWarnings)
	}
}
