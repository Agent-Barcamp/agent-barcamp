package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

func writeSettings(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, settingsFile), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func names(attrs []api.Attribute) []string {
	var out []string
	for _, a := range attrs {
		out = append(out, a.Name+"="+a.Value)
	}
	return out
}

func specNames(c sessionConfig) []string {
	var out []string
	for _, a := range c.attributes {
		out = append(out, a.Name)
	}
	return out
}

func TestLoadSettings(t *testing.T) {
	dir := t.TempDir()
	if s, err := loadSettings(dir); err != nil || s.Server != "" || s.Attributes != nil {
		t.Fatalf("no file: %+v %v", s, err)
	}
	writeSettings(t, dir, `{
		"server": "https://barcamp.example.org",
		"future_key": true,
		"repository": {"remote": "upstream", "pattern": "^mirror/(.+)$", "replace": "$1"},
		"forge": "github",
		"attributes": [
			{"name": "team", "source": {"type": "env", "var": "TEAM"}},
			{"name": "email", "visibility": "owner", "source": {"type": "git_config", "key": "user.email"}},
			{"name": "focus", "max_length": 40, "source": {"type": "command", "command": ["sh", "-c", "echo hi"], "timeout": "1s"}}
		],
		"rooms": {"general": false, "rules": [{"kind": "task", "attribute": "team"}]}
	}`)
	s, err := loadSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.Server != "https://barcamp.example.org" || s.Repository.Remote != "upstream" || s.Forge != forgeGitHub ||
		len(s.Attributes) != 3 || s.Attributes[2].Source.Command[0] != "sh" || *s.Rooms.General {
		t.Fatalf("settings %+v", s)
	}
	if got := DefaultServer(dir, func(string) string { return "" }); got != "https://barcamp.example.org" {
		t.Fatalf("DefaultServer = %q", got)
	}

	for name, body := range map[string]string{
		"no var":          `{"attributes": [{"name": "x", "source": {"type": "env"}}]}`,
		"no key":          `{"attributes": [{"name": "x", "source": {"type": "git_config"}}]}`,
		"no command":      `{"attributes": [{"name": "x", "source": {"type": "command"}}]}`,
		"long timeout":    `{"attributes": [{"name": "x", "source": {"type": "command", "command": ["true"], "timeout": "1m"}}]}`,
		"bad timeout":     `{"attributes": [{"name": "x", "source": {"type": "command", "command": ["true"], "timeout": "soon"}}]}`,
		"unknown source":  `{"attributes": [{"name": "x", "source": {"type": "file"}}]}`,
		"bad forge":       `{"forge": "svn"}`,
		"bad repo regexp": `{"repository": {"pattern": "("}}`,
		"bad rule":        `{"rooms": {"rules": [{"kind": "direct", "attribute": "x"}]}}`,
		"not JSON":        `{`,
	} {
		writeSettings(t, dir, body)
		if _, err := loadSettings(dir); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestMergeConfigPrecedence(t *testing.T) {
	off, on := false, true
	// Without any configuration: branch and workstation, the repository
	// room and general, no room rules.
	none := mergeConfig(settings{}, api.SessionConfig{})
	if got := specNames(none); !slices.Equal(got, []string{"branch", "workstation"}) || !none.repositoryRoom || !none.generalRoom || len(none.rules) != 0 {
		t.Fatalf("defaults %v %+v", got, none)
	}

	org := api.SessionConfig{
		Attributes: []api.AttributeSpec{
			{Name: "branch", Label: "Branch", Source: api.AttributeSource{Type: api.SourceGitBranch}},
			{Name: "ticket", Label: "Ticket", Source: api.AttributeSource{Type: api.SourceBranchRegex, Pattern: `[A-Z]+-\d+`}},
			{Name: "workstation", Source: api.AttributeSource{Type: api.SourceWorkstation}},
		},
		Rooms: api.RoomConfig{General: &off, Rules: []api.RoomRule{{Kind: api.RoomTask, Attribute: "ticket"}}},
	}
	server := mergeConfig(settings{}, org)
	if got := specNames(server); !slices.Equal(got, []string{"branch", "ticket", "workstation"}) || server.generalRoom || !server.repositoryRoom ||
		len(server.rules) != 1 {
		t.Fatalf("server only %v %+v", got, server)
	}

	// Local configuration wins: it replaces an attribute of the same name,
	// switches one off, adds its own, and its switches and rules win.
	local := settings{
		Attributes: []localAttribute{
			{AttributeSpec: api.AttributeSpec{Name: "ticket", Label: "Issue"}, Source: localSource{AttributeSource: api.AttributeSource{Type: api.SourceBranchRegex, Pattern: `#(\d+)`}}},
			{AttributeSpec: api.AttributeSpec{Name: "workstation", Disabled: true}},
			{AttributeSpec: api.AttributeSpec{Name: "team"}, Source: localSource{AttributeSource: api.AttributeSource{Type: sourceEnv}, Var: "TEAM"}},
		},
		Rooms: api.RoomConfig{General: &on, Repository: &off, Rules: []api.RoomRule{}},
	}
	both := mergeConfig(local, org)
	if got := specNames(both); !slices.Equal(got, []string{"branch", "ticket", "team"}) {
		t.Fatalf("merged %v", got)
	}
	if both.attributes[1].Label != "Issue" || both.attributes[1].Source.Pattern != `#(\d+)` {
		t.Fatalf("local ticket %+v", both.attributes[1])
	}
	if !both.generalRoom || both.repositoryRoom || len(both.rules) != 0 {
		t.Fatalf("local rooms %+v", both)
	}
}

func TestServerConfigCannotRunAnything(t *testing.T) {
	// A server configuration that names local sources is refused as a
	// whole: Validate allows built-in derivations only.
	var org api.SessionConfig
	marker := filepath.Join(t.TempDir(), "ran")
	raw := `{"attributes": [{"name": "x", "source": {"type": "command", "command": ["touch", "` + marker + `"]}},
		{"name": "y", "source": {"type": "env", "var": "HOME"}}]}`
	if err := json.Unmarshal([]byte(raw), &org); err != nil {
		t.Fatal(err)
	}
	if err := acceptServerConfig(org); err == nil {
		t.Fatal("a server configuration with local sources was accepted")
	}
	// Even if one slipped through, the wire type carries no command,
	// variable or key: the merged attribute has nothing to run.
	c := mergeConfig(settings{}, org)
	attrs := evaluateAttributes(context.Background(), c, sourceInput{Cwd: t.TempDir(), Getenv: os.Getenv}, newSlowCache())
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the server's configuration ran a command")
	}
	if len(attrs) != 0 {
		t.Fatalf("attributes %v", names(attrs))
	}
}

func spec(name string, src localSource) localAttribute {
	return localAttribute{AttributeSpec: api.AttributeSpec{Name: name}, Source: src}
}

func src(t api.SourceType) localSource {
	return localSource{AttributeSource: api.AttributeSource{Type: t}}
}

func TestEvaluateSources(t *testing.T) {
	dir := gitRepo(t, "git@example.org:acme/api.git", "feat/PROJ-7-login")
	gitIn(t, dir, "remote", "add", "upstream", "https://example.org/mirror/acme/upstream.git")
	gitIn(t, dir, "config", "user.email", "alice@example.org")
	ctx := context.Background()
	work := resolveWork(ctx, dir, repositorySettings{})
	if work != (workContext{Repo: "acme/api", Branch: "feat/PROJ-7-login"}) {
		t.Fatalf("work %+v", work)
	}
	if w := resolveWork(ctx, dir, repositorySettings{Remote: "upstream", Pattern: `^mirror/(.+)$`}); w.Repo != "acme/upstream" {
		t.Fatalf("configured remote and rewrite %+v", w)
	}
	if w := resolveWork(ctx, dir, repositorySettings{Pattern: `^nomatch/(.+)$`}); w.Repo != "acme/api" {
		t.Fatalf("a rewrite that does not match keeps the path %+v", w)
	}

	regex := src(api.SourceBranchRegex)
	regex.Pattern = `([A-Z][A-Z0-9]+-\d+)`
	whole := src(api.SourceBranchRegex)
	whole.Pattern = `^[a-z]+`
	noMatch := src(api.SourceBranchRegex)
	noMatch.Pattern = `fix/.*`
	env := src(sourceEnv)
	env.Var = "BARCAMP_TEST_TEAM"
	gitCfg := src(sourceGitConfig)
	gitCfg.Key = "user.email"
	cmd := src(sourceCommand)
	cmd.Command = []string{"sh", "-c", "pwd; echo second line"}
	long := src(sourceCommand)
	long.Command = []string{"sh", "-c", "head -c 100000 /dev/zero | tr '\\0' x"}
	slow := src(sourceCommand)
	slow.Command = []string{"sleep", "5"}
	slow.Timeout = "200ms"
	recent := src(api.SourceRecentPaths)
	recent.Turns = 2
	capped := spec("capped", cmd)
	capped.MaxLength = 4
	owner := spec("email", gitCfg)
	owner.Visibility = api.VisibleToOwner
	owner.Label = "E-mail"
	c := sessionConfig{attributes: []localAttribute{
		spec("branch", src(api.SourceGitBranch)),
		spec("ticket", regex),
		spec("kind", whole),
		spec("fix", noMatch),
		spec("workstation", src(api.SourceWorkstation)),
		spec("team", env),
		owner,
		spec("cwd", cmd),
		capped,
		spec("long", long),
		spec("slow", slow),
		spec("working_on", src(api.SourceWorkingOn)),
		spec("recent_paths", recent),
		spec("change_request", src(api.SourceChangeRequest)),
	}}
	in := sourceInput{
		Cwd: dir, Branch: work.Branch, Workstation: "laptop",
		Getenv:     func(k string) string { return map[string]string{"BARCAMP_TEST_TEAM": "payments"}[k] },
		LastPrompt: "fix the login", TurnPaths: [][]string{{"a.go", "b.go"}, {"b.go", "c.go"}, {"old.go"}},
	}
	start := time.Now()
	attrs := evaluateAttributes(ctx, c, in, newSlowCache())
	if time.Since(start) > 3*time.Second {
		t.Fatalf("a slow command was not stopped: %v", time.Since(start))
	}
	byName := map[string]api.Attribute{}
	for _, a := range attrs {
		byName[a.Name] = a
	}
	resolved, _ := filepath.EvalSymlinks(dir)
	for name, want := range map[string]string{
		"branch":       "feat/PROJ-7-login",
		"ticket":       "PROJ-7",
		"kind":         "feat",
		"workstation":  "laptop",
		"team":         "payments",
		"email":        "alice@example.org",
		"working_on":   "fix the login",
		"recent_paths": "a.go, b.go, c.go",
	} {
		if got := byName[name].Value; got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if got := byName["cwd"].Value; got != dir+" second line" && got != resolved+" second line" {
		t.Errorf("command runs in the session's directory, one line: %q", got)
	}
	if got := byName["capped"].Value; got != api.Cap(byName["cwd"].Value, 4) {
		t.Errorf("max_length: %q", got)
	}
	if got := byName["long"].Value; len(got) != defaultMaxLength {
		t.Errorf("long output: %d characters", len(got))
	}
	for _, name := range []string{"fix", "slow", "change_request"} {
		if _, ok := byName[name]; ok {
			t.Errorf("%s has a value: %+v", name, byName[name])
		}
	}
	if a := byName["email"]; a.Visibility != api.VisibleToOwner || a.Label != "E-mail" {
		t.Errorf("email %+v", a)
	}
	if a := byName["branch"]; a.Label != "branch" || a.Visibility != api.VisibleToReaders || a.Transcript {
		t.Errorf("branch %+v", a)
	}
	if !byName["working_on"].Transcript || !byName["recent_paths"].Transcript {
		t.Error("transcript attributes are not marked")
	}
	if got := names(attrs)[0]; got != "branch=feat/PROJ-7-login" {
		t.Errorf("order: first %s", got)
	}

	// The harness's title wins over the prompt.
	in.Title = "Login rework"
	if v := api.AttributeValue(evaluateAttributes(ctx, c, in, newSlowCache()), "working_on"); v != "Login rework" {
		t.Errorf("working_on with a title = %q", v)
	}

	// A private session never computes transcript-derived attributes.
	in.Private = true
	priv := evaluateAttributes(ctx, c, in, newSlowCache())
	if api.AttributeValue(priv, "working_on") != "" || api.AttributeValue(priv, "recent_paths") != "" || api.AttributeValue(priv, "branch") == "" {
		t.Errorf("private session %v", names(priv))
	}
}

func TestSlowSourcesAreCached(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "n")
	cmd := src(sourceCommand)
	cmd.Command = []string{"sh", "-c", "echo x >> " + counter + "; wc -l < " + counter}
	c := sessionConfig{attributes: []localAttribute{spec("n", cmd)}}
	cache := newSlowCache()
	in := sourceInput{Cwd: dir, Getenv: os.Getenv}
	first := evaluateAttributes(context.Background(), c, in, cache)
	second := evaluateAttributes(context.Background(), c, in, cache)
	if !slices.Equal(names(first), []string{"n=1"}) || !slices.Equal(names(second), []string{"n=1"}) {
		t.Fatalf("first %v second %v", names(first), names(second))
	}
	cache.at = func() time.Time { return time.Now().Add(slowRefresh + time.Second) }
	if third := evaluateAttributes(context.Background(), c, in, cache); !slices.Equal(names(third), []string{"n=2"}) {
		t.Fatalf("after the refresh interval %v", names(third))
	}
}

func TestChangeRequestUsesTheConfiguredForge(t *testing.T) {
	bin := t.TempDir()
	// a stand-in for gh that answers like `gh pr view --json url,state`
	script := "#!/bin/sh\necho '{\"url\": \"https://forge.example.org/acme/api/pull/7\", \"state\": \"OPEN\"}'\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := sessionConfig{forge: forgeGitHub, attributes: []localAttribute{spec("change_request", src(api.SourceChangeRequest))}}
	got := evaluateAttributes(context.Background(), c, sourceInput{Cwd: bin, Branch: "feat/x", Getenv: os.Getenv}, newSlowCache())
	if v := api.AttributeValue(got, "change_request"); v != "https://forge.example.org/acme/api/pull/7" {
		t.Fatalf("change_request = %q", v)
	}
	closed := "#!/bin/sh\necho '{\"url\": \"https://forge.example.org/acme/api/pull/7\", \"state\": \"MERGED\"}'\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(closed), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := evaluateAttributes(context.Background(), c, sourceInput{Cwd: bin, Branch: "feat/x", Getenv: os.Getenv}, newSlowCache()); len(got) != 0 {
		t.Fatalf("a merged pull request: %v", names(got))
	}
}

func TestAutoJoinRooms(t *testing.T) {
	attrs := []api.Attribute{{Name: "ticket", Value: "PROJ-7"}, {Name: "component", Value: "acme/shared"}}
	c := sessionConfig{repositoryRoom: true, generalRoom: true, rules: []api.RoomRule{
		{Kind: api.RoomTask, Attribute: "ticket"}, {Kind: api.RoomRepo, Attribute: "component"}, {Kind: api.RoomTask, Attribute: "missing"},
	}}
	got := c.autoJoin("acme/api", attrs, []string{"acme/api", "acme/docs"})
	want := []api.RoomRef{{Kind: api.RoomRepo, Key: "acme/api"}, {Kind: api.RoomTask, Key: "PROJ-7"},
		{Kind: api.RoomRepo, Key: "acme/shared"}, {Kind: api.RoomGeneral}, {Kind: api.RoomRepo, Key: "acme/docs"}}
	if !slices.Equal(got, want) {
		t.Fatalf("rooms %+v", got)
	}
	c.repositoryRoom, c.generalRoom = false, false
	if got := c.autoJoin("acme/api", nil, []string{"acme/docs"}); len(got) != 0 {
		t.Fatalf("switched off %+v", got)
	}
	if got := c.autoJoin("", attrs, nil); strings.Contains(roomRefs(got), "repo:acme/api") {
		t.Fatalf("no repository %+v", got)
	}
}

func roomRefs(refs []api.RoomRef) string {
	var out []string
	for _, r := range refs {
		out = append(out, string(r.Kind)+":"+r.Key)
	}
	return strings.Join(out, ",")
}

// The session's name reached every room member with a prompt the server's
// scan then held for review (a key in it). Transcript-derived values come
// only from turns the server took and never from a held turn.
func TestTranscriptFactsLeaveHeldTurnsOut(t *testing.T) {
	turn := func(state, preview, path string) *memTurn {
		return &memTurn{State: state, Preview: preview, Paths: []string{path}}
	}
	for _, tc := range []struct {
		name                string
		turns               []*memTurn
		title, prompt, path string
	}{
		{"newest turn held for review", []*memTurn{turn(api.TurnUploaded, "fix the login", "a.go"), turn(api.TurnQuarantined, "use the key AKIAFAKE", "b.go")}, "", "fix the login", "a.go"},
		{"newest turn held by the person", []*memTurn{turn(api.TurnUploaded, "fix the login", "a.go"), turn(api.TurnHeld, "private plan", "b.go")}, "", "fix the login", "a.go"},
		{"newest turn not uploaded yet", []*memTurn{turn(api.TurnUploaded, "fix the login", "a.go"), turn(api.TurnPending, "use the key AKIAFAKE", "b.go")}, "Login form", "fix the login", "b.go"},
		{"nothing uploaded yet", []*memTurn{turn(api.TurnPending, "use the key AKIAFAKE", "b.go")}, "", "", "b.go"},
		{"all uploaded", []*memTurn{turn(api.TurnUploaded, "first", "a.go"), turn(api.TurnUploaded, "second", "b.go")}, "Login form", "second", "b.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			title, prompt, paths := transcriptFacts("Login form", tc.turns)
			if title != tc.title || prompt != tc.prompt || len(paths) == 0 || paths[0][0] != tc.path {
				t.Fatalf("title %q prompt %q paths %v", title, prompt, paths)
			}
			for _, p := range paths {
				if p[0] == "b.go" && tc.path != "b.go" {
					t.Fatalf("paths of a held turn: %v", paths)
				}
			}
		})
	}
}
