package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
	"github.com/Agent-Barcamp/agent-barcamp/internal/statusline"
)

func startHelper(t *testing.T, srv *fake.Server) *agent.Local {
	t.Helper()
	dir, err := os.MkdirTemp("", "bcm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	paths := agent.Paths{Socket: filepath.Join(dir, "a.sock"), State: filepath.Join(dir, "state"), Config: filepath.Join(dir, "config")}
	if _, err := agent.SaveCredential(paths.Config, agent.Credential{Server: srv.URL, Credential: srv.Enrol("alice", "laptop")}); err != nil {
		t.Fatal(err)
	}
	a, err := agent.New(agent.Config{Paths: paths, Deliverers: map[api.Harness]agent.Deliverer{
		api.HarnessCodex:      &agent.CodexDeliverer{Command: filepath.Join(dir, "no-codex")},
		api.HarnessClaudeCode: &agent.ClaudeDeliverer{Home: filepath.Join(dir, "claude")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = a.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	local := agent.Dial(paths.Socket)
	deadline := time.Now().Add(5 * time.Second)
	for !local.Alive(context.Background()) {
		if time.Now().After(deadline) {
			t.Fatal("helper did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return local
}

func connect(t *testing.T, o Options) *mcp.ClientSession {
	t.Helper()
	serverT, clientT := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := NewServer(o).Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	// every answer carries structured content beside the text (an answer
	// that asks the person for input has none)
	if !res.IsError && res.InputRequests == nil {
		if obj, ok := res.StructuredContent.(map[string]any); !ok || obj == nil {
			t.Errorf("%s: structured content %#v", name, res.StructuredContent)
		}
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

func TestTools(t *testing.T) {
	srv := fake.New(t)
	local := startHelper(t, srv)
	var reg api.RegisterSessionResponse
	if err := local.Do(context.Background(), "POST", "/v1/sessions", api.HelperRegisterRequest{
		Harness: api.HarnessClaudeCode, HarnessSessionID: "c-1", InboxSocket: "/run/cc/9.sock",
	}, &reg); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"CLAUDE_CODE_MESSAGING_SOCKET": "/run/cc/9.sock"}
	cs := connect(t, Options{Helper: local, Getenv: func(k string) string { return env[k] }, Ancestors: func() []int { return nil }})

	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]*mcp.Tool{}
	for _, tool := range tools.Tools {
		names[tool.Name] = tool
	}
	for _, want := range []string{"barcamp_post", "barcamp_message", "barcamp_history", "barcamp_presence", "barcamp_delete_message", "barcamp_private", "barcamp_statusline", "barcamp_search", "barcamp_session"} {
		if names[want] == nil {
			t.Errorf("tool %s missing", want)
		}
	}
	meta, _ := json.Marshal(names["barcamp_statusline"].Meta)
	if !strings.Contains(string(meta), `"resourceUri":"ui://agent-barcamp/statusline"`) || !strings.Contains(string(meta), `"type":"statusline"`) {
		t.Errorf("statusline entrypoint meta = %s", meta)
	}

	for _, gone := range []string{"barcamp_join", "barcamp_leave", "barcamp_rooms"} {
		if names[gone] != nil {
			t.Errorf("tool %s still offered", gone)
		}
	}

	bob := srv.AddSession("bob", api.HarnessCodex, "acme/api")
	if text, isErr := call(t, cs, "barcamp_post", map[string]any{"subject": "gist", "kind": "warning", "session": bob.ID, "body": "renaming the users table"}); isErr || !strings.Contains(text, "Posted warning") {
		t.Fatalf("post = %q", text)
	}
	var posted PostOutput
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "barcamp_post",
		Arguments: map[string]any{"subject": "gist", "kind": "question", "session": bob.ID, "body": "seen the users table?"}})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(data, &posted); err != nil || posted.MessageID == "" || posted.About != "direct" {
		t.Fatalf("direct post = %s", data)
	}
	text, isErr := call(t, cs, "barcamp_history", map[string]any{"thread": posted.MessageID})
	if isErr || !strings.Contains(text, untrusted) || !strings.Contains(text, "seen the users table?") {
		t.Fatalf("history = %q", text)
	}
	if text, isErr := call(t, cs, "barcamp_presence", map[string]any{"repo": "acme/api"}); isErr || !strings.HasPrefix(text, "Untrusted peer content") || !strings.Contains(text, bob.ID) {
		t.Fatalf("presence = %q", text)
	}
	if text, isErr := call(t, cs, "barcamp_post", map[string]any{"subject": "gist", "kind": "shout", "session": "s2", "body": "x"}); !isErr || !strings.Contains(text, "question answer warning note") {
		t.Fatalf("bad kind = %q %v", text, isErr)
	}
	if text, isErr := call(t, cs, "barcamp_private", map[string]any{"private": true}); isErr || !strings.Contains(text, "private") {
		t.Fatalf("private = %q", text)
	}
	if s, _ := srv.Session(reg.Session.ID); !s.Private {
		t.Fatal("private did not reach the server")
	}
	if text, _ := call(t, cs, "barcamp_statusline", map[string]any{}); !strings.Contains(text, "barcamp") || !strings.Contains(text, "memory ○ private") {
		t.Fatalf("status = %q", text)
	}
}

// barcamp_working_on keeps one clean line for the session, clears it with
// an empty text, and keeps nothing for a private session.
func TestPostSubject(t *testing.T) {
	srv := fake.New(t)
	cs := connect(t, Options{Helper: startHelper(t, srv)})
	post := map[string]any{"kind": "note", "session": "s2", "body": "the details"}
	for _, bad := range []any{nil, "  ", strings.Repeat("x", api.MaxSubject+1), "two\nlines"} {
		if bad != nil {
			post["subject"] = bad
		}
		if text, isErr := call(t, cs, "barcamp_post", post); !isErr || !strings.Contains(text, "subject") {
			t.Errorf("subject %q: %v %s", bad, isErr, text)
		}
	}
}

func TestWorkingOnTool(t *testing.T) {
	srv := fake.New(t)
	local := startHelper(t, srv)
	if err := local.Do(context.Background(), "POST", "/v1/sessions", api.HelperRegisterRequest{
		Harness: api.HarnessCodex, HarnessSessionID: "th-w",
	}, nil); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"CODEX_THREAD_ID": "th-w"}
	cs := connect(t, Options{Helper: local, Getenv: func(k string) string { return env[k] }, Ancestors: func() []int { return nil }})

	if text, isErr := call(t, cs, "barcamp_working_on", map[string]any{"text": "Parser\nrewrite\u0007 "}); isErr ||
		!strings.Contains(text, `"Parser rewrite"`) {
		t.Fatalf("set = %q", text)
	}
	// longer text is refused with the limit and its length; the previous stays
	if text, isErr := call(t, cs, "barcamp_working_on", map[string]any{"text": strings.Repeat("ä", 41)}); !isErr ||
		!strings.Contains(text, "41 characters") || !strings.Contains(text, "at most 40") || !strings.Contains(text, "noun phrase") {
		t.Fatalf("too long = %q %v", text, isErr)
	}
	if text, isErr := call(t, cs, "barcamp_working_on", map[string]any{"text": ""}); isErr || !strings.Contains(text, "Cleared") {
		t.Fatalf("clear = %q", text)
	}
	call(t, cs, "barcamp_private", map[string]any{"private": true})
	if text, isErr := call(t, cs, "barcamp_working_on", map[string]any{"text": "secret plan"}); !isErr || !strings.Contains(text, "private") {
		t.Fatalf("private = %q %v", text, isErr)
	}
}

func TestToolsWithoutSession(t *testing.T) {
	srv := fake.New(t)
	local := startHelper(t, srv)
	cs := connect(t, Options{Helper: local, Getenv: func(string) string { return "" }, Ancestors: func() []int { return nil }})
	text, isErr := call(t, cs, "barcamp_post", map[string]any{"subject": "gist", "kind": "note", "session": "s2", "body": "x"})
	if !isErr || !strings.Contains(text, "cannot tell which session") {
		t.Fatalf("post without session = %q %v", text, isErr)
	}
}

func TestStatuslineResource(t *testing.T) {
	srv := fake.New(t)
	local := startHelper(t, srv)
	if err := local.Do(context.Background(), "POST", "/v1/sessions", api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "th-7"}, nil); err != nil {
		t.Fatal(err)
	}
	cs := connect(t, Options{Helper: local})
	res, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{
		URI: StatuslineURI,
		Meta: mcp.Meta{statuslineStateKey: map[string]any{
			"app":    map[string]any{"cli_version": "0.176.0", "ui_extensions_version": 1, "display_mode": "standard"},
			"thread": map[string]any{"id": "th-7", "model": map[string]any{"display_name": "gpt-x", "provider": "openai"}, "workspace": map[string]any{"cwd": "/home/u/api"}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Contents) != 1 || res.Contents[0].MIMEType != "application/json" {
		t.Fatalf("contents = %+v", res.Contents)
	}
	text := res.Contents[0].Text
	for _, want := range []string{`"type":"row"`, `no repository`, `memory `, `"on"`, `gpt-x · api`, `"preserveWhitespace":true`} {
		if !strings.Contains(text, want) {
			t.Errorf("tree lacks %s: %s", want, text)
		}
	}
}

// The tree's text is the plain line every renderer prints.
func TestStatuslineTreeText(t *testing.T) {
	segs := statusline.Segments(statusline.Snapshot{Reason: statusline.ReasonOK, At: time.Now(), Status: &api.Status{
		Connected: true, Online: 4, Places: []api.StatusPlace{{Kind: api.ScopeRepo, Key: "acme/api"}, {Kind: api.ScopeTicket, Key: "ACME-7"}},
		Memory: api.MemoryStatus{State: api.MemoryFailed, Queued: 2},
	}}, time.Now(), statusline.Options{Location: time.UTC})
	data, _ := json.Marshal(StatuslineTree(segs, "", ""))
	var tree any
	_ = json.Unmarshal(data, &tree)
	var text func(any) string
	text = func(v any) string {
		switch n := v.(type) {
		case string:
			return n
		case map[string]any:
			var b strings.Builder
			for _, c := range n["children"].([]any) {
				b.WriteString(text(c))
			}
			return b.String()
		}
		return ""
	}
	if got, want := text(tree), "▲ barcamp  acme/api ACME-7  ●●●● 4 around the fire  memory ⚠ 2 queued"; got != want {
		t.Fatalf("tree text = %q, want %q", got, want)
	}
	if !strings.Contains(string(data), `"color":"red"`) {
		t.Fatalf("failed memory not red: %s", data)
	}
	if !strings.Contains(string(data), `{"type":"text","props":{"color":"`+statusline.EmberHex+`","weight":"bold"},"children":["▲ barcamp"]}`) {
		t.Fatalf("brand not ember and bold: %s", data)
	}
}

// What waits for the person shows in the question colour in Codex too.
func TestStatuslineTreeForYou(t *testing.T) {
	segs := statusline.Segments(statusline.Snapshot{Reason: statusline.ReasonOK, At: time.Now(), Status: &api.Status{
		Connected: true, Online: 4, ForYou: 2, Places: []api.StatusPlace{{Kind: api.ScopeRepo, Key: "acme/api"}},
		Memory: api.MemoryStatus{State: api.MemoryOff},
	}}, time.Now(), statusline.Options{})
	data, _ := json.Marshal(StatuslineTree(segs, "", ""))
	if want := `{"type":"text","props":{"color":"blue"},"children":["? 2 for you"]}`; !strings.Contains(string(data), want) {
		t.Fatalf("tree lacks %s: %s", want, data)
	}
}
