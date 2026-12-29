package mcp

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

const (
	site    = "https://barcamp.example.org"
	roomID  = "11111111-1111-1111-1111-111111111111"
	msgID   = "22222222-2222-2222-2222-222222222222"
	rootID  = "33333333-3333-3333-3333-333333333333"
	sessID  = "44444444-4444-4444-4444-444444444444"
	otherID = "55555555-5555-5555-5555-555555555555"
)

// auditAnswers is a helper with a session of its own (me) and a thread about
// a path of a repository.
func auditAnswers() map[string]any {
	at := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	about := &api.Scope{Kind: api.ScopePath, Repo: "acme/platform", Key: "gateway/refill"}
	root := api.Message{ID: rootID, Seq: 1, RoomID: roomID, Kind: api.KindQuestion, Body: "who owns refill?", Replies: 1,
		Author: api.Principal{Person: "dave", SessionID: otherID, SessionName: "Refill"}, CreatedAt: at, Scope: about, About: about}
	reply := api.Message{ID: msgID, Seq: 2, RoomID: roomID, Kind: api.KindAnswer, Body: "carol does", ThreadID: rootID,
		Author: api.Principal{Person: "erin", DisplayName: "Erin"}, CreatedAt: at.Add(time.Minute), About: about}
	thread := api.MessagePage{Messages: []api.Message{reply, root}}
	return map[string]any{
		"/v1/status":                                  api.Status{Server: site},
		"/v1/sessions/resolve?pids=":                  api.HelperSession{SessionID: sessID, HarnessSessionID: "h-me"},
		"/v1/messages/" + msgID:                       api.MessageLookup{Message: reply, ThreadRoot: &root},
		"/v1/messages/" + rootID:                      api.MessageLookup{Message: root},
		"/v1/messages/" + rootID + "/thread?limit=20": thread,
		"/v1/messages/" + rootID + "/thread?limit=20&mark_read=" + sessID: thread,
		"/v1/messages/" + msgID + "/thread?limit=20&mark_read=" + sessID:  thread,
		"/v1/sessions/" + otherID: api.Session{ID: otherID, State: api.StateEnded},
		"POST /v1/messages":       api.Message{ID: "new", RoomID: roomID, Kind: api.KindQuestion},
	}
}

// TestRefsAndLinks checks that the tools take the references an agent
// sees elsewhere: message tags and web UI links, those of servers before
// 0.18.0 included.
func TestRefsAndLinks(t *testing.T) {
	_, callTool := stubTools(t, auditAnswers())
	refs := []string{msgID, "[barcamp:msg:" + msgID + "]", site + "/messages/" + msgID, site + "/messages/" + rootID + "#m-" + msgID,
		site + "/rooms/" + roomID + "#m-" + msgID}
	for _, ref := range refs {
		text := must(t, callTool, "barcamp_message", map[string]any{"message": ref})
		var got messageResult
		untrustedJSON(t, text, &got)
		if got.Msg.ID != msgID || got.Msg.Body != "carol does" || got.Msg.About != "path:acme/platform:gateway/refill" ||
			got.Answers == nil || got.Answers.ID != rootID {
			t.Fatalf("%s: %+v", ref, got)
		}
	}
	// a thread link of an older server opens its root with the thread
	var got messageResult
	untrustedJSON(t, must(t, callTool, "barcamp_message", map[string]any{"message": site + "/rooms/" + roomID + "?thread=" + rootID}), &got)
	if got.Msg.ID != rootID || len(got.Thread) != 1 || got.Thread[0].ID != msgID {
		t.Fatalf("thread link %+v", got)
	}
	// a thread is named by any of its messages
	for _, ref := range append(refs, rootID, site+"/rooms/"+roomID+"?thread="+rootID) {
		text := must(t, callTool, "barcamp_history", map[string]any{"thread": ref})
		if !strings.Contains(text, "carol does") || !strings.Contains(text, "History of thread "+rootID) {
			t.Fatalf("thread %q: %q", ref, text)
		}
	}
	// a page that is no one thing says which tool reads it
	if text, isErr := callTool("barcamp_message", map[string]any{"message": site + "/responsibilities?scope=repo:acme/api"}); !isErr || !strings.Contains(text, "barcamp_who") {
		t.Fatalf("responsibilities page: %q", text)
	}
	if text, isErr := callTool("barcamp_history", map[string]any{"thread": "nope"}); !isErr || !strings.Contains(text, "no message nope") {
		t.Fatalf("unknown message: %q", text)
	}
}

// A server before 0.18.0 has neither threads nor presence by scope: the
// tools say that it must be updated.
func TestOlderServerIsNamed(t *testing.T) {
	answers := scopeAnswers()
	noRoute := &agent.LocalError{Status: 404}
	answers["/v1/messages/"+rootID+"/thread?limit=20&mark_read="+sessID] = noRoute
	answers["/v1/messages/"+rootID+"/thread?limit=20"] = noRoute
	answers["/v1/presence?repo=acme%2Fplatform&session="+sessID] = noRoute
	answers["POST /v1/messages"] = &agent.LocalError{Status: 400,
		Body: api.Error{Code: "bad_request", Message: "set exactly one of room_id and to_session_id"}}
	_, callTool := stubTools(t, answers)
	for tool, args := range map[string]map[string]any{
		"barcamp_history":  {"thread": rootID},
		"barcamp_presence": {},
		"barcamp_post":     {"subject": "gist", "kind": "answer", "thread": rootID, "body": "x"},
	} {
		if text, isErr := callTool(tool, args); !isErr || !strings.Contains(text, "server must be updated") {
			t.Errorf("%s: %q", tool, text)
		}
	}
	// the message itself still shows
	text := must(t, callTool, "barcamp_message", map[string]any{"message": rootID})
	if !strings.Contains(text, "who owns refill?") || !strings.Contains(text, "server must be updated") {
		t.Errorf("message: %q", text)
	}
}

// TestLinksOfTheWebUI runs every link the web UI's templates write to a
// session, room or page through the link parser.
func TestLinksOfTheWebUI(t *testing.T) {
	files, err := filepath.Glob("../web/templates/*.html")
	if err != nil || len(files) == 0 {
		t.Skip("no web templates")
	}
	href := regexp.MustCompile(`href="(/[^"]*)"`)
	action := regexp.MustCompile(`\{\{[^}]*\}\}`)
	seen := 0
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range href.FindAllStringSubmatch(string(data), -1) {
			raw := action.ReplaceAllString(m[1], "7")
			if strings.HasPrefix(raw, "/static/") || strings.HasPrefix(raw, "/auth") || strings.HasPrefix(raw, "/logout") {
				continue
			}
			u, err := url.Parse(site + raw)
			if err != nil {
				t.Fatalf("%s: %v", raw, err)
			}
			l, err := readLink(u)
			if err != nil {
				t.Errorf("%s (%s): %v", m[1], filepath.Base(f), err)
				continue
			}
			seen++
			if q := u.Query(); q.Get("thread") != "" && l.Thread == "" ||
				q.Get("turn") != "" && l.Turn == 0 ||
				q.Get("page") != "" && strings.HasPrefix(u.Path, "/sessions/") && l.FromTurn == 0 && l.Turn == 0 {
				t.Errorf("%s: parameters lost in %+v", raw, l)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no links found")
	}
	if l, _ := readLink(mustURL(t, site+"/sessions/s1?page=3")); l.FromTurn != 51 {
		t.Fatalf("page 3 starts at turn %d", l.FromTurn)
	}
}

func mustURL(t *testing.T, s string) *url.URL {
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// TestPostSaysWhoSeesIt checks the delivery facts of a post.
func TestPostSaysWhoSeesIt(t *testing.T) {
	h, callTool := stubTools(t, auditAnswers())
	text := must(t, callTool, "barcamp_post", map[string]any{"subject": "gist", "kind": "question", "thread": rootID, "body": "anyone?"})
	if !strings.Contains(text, "Nobody is woken") {
		t.Fatalf("thread question without mentions: %q", text)
	}
	text = must(t, callTool, "barcamp_post", map[string]any{"subject": "gist", "kind": "question", "session": otherID, "body": "there?"})
	if !strings.Contains(text, "is stopped") || !strings.Contains(text, "is not delivered to it") {
		t.Fatalf("question to a stopped session: %q", text)
	}
	away := auditAnswers()
	away["/v1/sessions/"+otherID] = api.Session{ID: otherID, State: api.StateAway}
	_, callAway := stubTools(t, away)
	text = must(t, callAway, "barcamp_post", map[string]any{"subject": "gist", "kind": "question", "session": otherID, "body": "there?"})
	if !strings.Contains(text, "is away") || !strings.Contains(text, "heard from again") {
		t.Fatalf("question to a silent session: %q", text)
	}
	// the thread alone answers
	text = must(t, callTool, "barcamp_post", map[string]any{"subject": "gist", "kind": "answer", "thread": "[barcamp:msg:" + rootID + "]",
		"body": "yes"})
	if !strings.Contains(text, "wakes the session that asked") {
		t.Fatalf("answer: %q", text)
	}
	req, _ := h.bodies["POST /v1/messages"].(api.PostMessageRequest)
	if req.ThreadID != rootID || req.RoomID != "" || req.Scope != nil || req.ToSessionID != "" {
		t.Fatalf("answer request %+v", req)
	}
}

// TestInboxTool checks the agent's inbox and its ready answer calls.
func TestInboxTool(t *testing.T) {
	const thirdID = "66666666-6666-6666-6666-666666666666"
	answers := auditAnswers()
	answers["/v1/inbox?session="+sessID] = api.Inbox{Items: []api.InboxItem{
		{ID: rootID, Type: api.InboxQuestion, Reason: api.ReasonAskedSession, ThreadID: rootID,
			About:  &api.Scope{Kind: api.ScopeTicket, Key: "ACME-7"},
			Author: api.Principal{Person: "dave", SessionID: otherID}, Body: "who owns refill?"},
		{ID: msgID, Type: api.InboxQuestion, Reason: api.ReasonAskedSession, ThreadID: thirdID, Direct: true,
			Author: api.Principal{Person: "dave", SessionID: otherID}, Body: "and now?"},
		{ID: "turn:x:3", Type: api.InboxHeldTurn, Reason: api.ReasonHeld, SessionID: "x", TurnSeq: 3, Rules: []string{"aws"}},
	}}
	_, callTool := stubTools(t, answers)
	text := must(t, callTool, "barcamp_inbox", map[string]any{})
	for _, want := range []string{
		`barcamp_post kind answer, thread \"` + rootID + `\"`, `"about":"ticket:ACME-7"`,
		`barcamp_post kind answer, thread \"` + thirdID + `\"`, `"about":"direct"`, `"turn":3`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("inbox lacks %s: %s", want, text)
		}
	}
}

// TestHistoryCap checks that history fits the answer limit, cuts long
// bodies and says how to read on.
func TestHistoryCap(t *testing.T) {
	answers := auditAnswers()
	var msgs []api.Message
	for i := range 30 {
		msgs = append(msgs, api.Message{ID: "m", Seq: int64(100 - i), RoomID: roomID, Kind: api.KindNote, Body: strings.Repeat("x", 3000), ThreadID: rootID})
	}
	answers["/v1/messages/"+rootID+"/thread?limit=20&mark_read="+sessID] = api.MessagePage{Messages: msgs[:20], Truncated: true, NextBefore: 81}
	_, callTool := stubTools(t, answers)
	text := must(t, callTool, "barcamp_history", map[string]any{"thread": rootID})
	if len(text) > maxResultBytes || !strings.Contains(text, "cut_bytes") || !strings.Contains(text, "barcamp_message") ||
		!strings.Contains(text, "before=") {
		t.Fatalf("history of %d bytes: %.400s", len(text), text)
	}
}

// TestConfirmations checks that capture and deletions wait for the
// person's confirmation, and are refused without a client that can ask.
func TestConfirmations(t *testing.T) {
	answers := auditAnswers()
	answers["POST /v1/sessions/h-me/private"] = nil
	answers["DELETE /v1/turns/h-me/3"] = nil
	answers["DELETE /v1/sessions/h-me/transcript"] = nil
	h, callTool := stubTools(t, answers)
	if text, isErr := callTool("barcamp_private", map[string]any{"private": false}); !isErr || !strings.Contains(text, "confirmation") {
		t.Fatalf("public without elicitation: %q", text)
	}
	if text, isErr := callTool("barcamp_delete_memory", map[string]any{"what": "session"}); !isErr || !strings.Contains(text, "confirmation") {
		t.Fatalf("delete without elicitation: %q", text)
	}
	if _, called := h.bodies["DELETE /v1/sessions/h-me/transcript"]; called {
		t.Fatal("deleted without confirmation")
	}
	must(t, callTool, "barcamp_private", map[string]any{"private": true})

	accept := true
	cs := connectWith(t, Options{Helper: h, Getenv: func(string) string { return "" }, Ancestors: func() []int { return nil }},
		&mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": accept}}, nil
		}})
	if text, _ := call(t, cs, "barcamp_delete_memory", map[string]any{"what": "turn", "turn": 3}); !strings.Contains(text, "Deleted turn 3") {
		t.Fatalf("confirmed deletion: %q", text)
	}
	accept = false
	if text, _ := call(t, cs, "barcamp_private", map[string]any{"private": false}); !strings.Contains(text, "did not confirm") {
		t.Fatalf("declined: %q", text)
	}
}

func connectWith(t *testing.T, o Options, copts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	serverT, clientT := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := NewServer(o).Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, copts).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// TestToolSchemas checks enums and annotations in the tool list.
func TestToolSchemas(t *testing.T) {
	cs := connect(t, Options{Helper: &stubHelper{}, Getenv: func(string) string { return "" }, Ancestors: func() []int { return nil }})
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*mcp.Tool{}
	for _, tool := range tools.Tools {
		byName[tool.Name] = tool
	}
	schema, _ := json.Marshal(byName["barcamp_post"].InputSchema)
	if !strings.Contains(string(schema), `"enum":["question","answer","warning","note"]`) {
		t.Fatalf("post schema %s", schema)
	}
	for _, name := range []string{"barcamp_search", "barcamp_history", "barcamp_session", "barcamp_inbox", "barcamp_message", "barcamp_presence"} {
		if a := byName[name].Annotations; a == nil || !a.ReadOnlyHint {
			t.Errorf("%s is not read-only", name)
		}
	}
	for _, name := range []string{"barcamp_delete_message", "barcamp_delete_memory"} {
		if a := byName[name].Annotations; a == nil || a.DestructiveHint == nil || !*a.DestructiveHint {
			t.Errorf("%s is not destructive", name)
		}
	}
}

// TestSessionReadDetails checks tool inputs, the end of long outputs, the
// ready call for the rest of a cut part, turn times, outcomes and the hint
// when a message id is passed as a session.
func TestSessionReadDetails(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	answers := sessionAnswers(at)
	log := strings.Repeat("ok step\n", 600) + "UPGRADE FAILED: timed out"
	answers["/v1/sessions/s1/turns?from=5&limit=2"] = []api.Turn{{TurnSeq: 5, Entries: []api.TranscriptEntry{
		te(at, "user", "deploy"), te(at, "tool", "Tool result: "+log)}}}
	_, callTool := stubTools(t, answers)

	var got sessionResult
	untrustedJSON(t, must(t, callTool, "barcamp_session", map[string]any{"session": "s1", "from_turn": 2, "turns": 1,
		"include_tool_input": true}), &got)
	text, _ := json.Marshal(got.Turns)
	if !strings.Contains(string(text), `old_string`) || got.Turns[0].Start.IsZero() {
		t.Fatalf("tool input / start: %s", text)
	}
	untrustedJSON(t, must(t, callTool, "barcamp_session", map[string]any{"session": "s1"}), &got)
	if got.Index[1].Outcome == "" {
		t.Fatalf("no outcome in %+v", got.Index[1])
	}

	untrustedJSON(t, must(t, callTool, "barcamp_session", map[string]any{"session": "s1", "from_turn": 5, "turns": 1,
		"include_tool_output": true}), &got)
	out := got.Turns[0].Parts[len(got.Turns[0].Parts)-1]
	if out.CutBytes <= 0 || out.Rest == nil || out.Rest.PartOffset != len(out.Text) || out.Rest.Offset != out.N {
		t.Fatalf("cut part %+v", out)
	}
	untrustedJSON(t, must(t, callTool, "barcamp_session", map[string]any{"session": "s1", "from_turn": 5, "turns": 1,
		"include_tool_output": true, "tail": true}), &got)
	out = got.Turns[0].Parts[len(got.Turns[0].Parts)-1]
	if !strings.HasSuffix(out.Text, "UPGRADE FAILED: timed out") || out.CutBytes >= 0 {
		t.Fatalf("tail part %+v", out)
	}

	if text, isErr := callTool("barcamp_session", map[string]any{"session": "m1"}); !isErr || !strings.Contains(text, "barcamp_message") {
		t.Fatalf("message id as session: %q", text)
	}
	if text, isErr := callTool("barcamp_session", map[string]any{"message": "m-person"}); !isErr || !strings.Contains(text, "barcamp_message") {
		t.Fatalf("message by a person: %q", text)
	}
}

// TestSearchRowsAndHints checks the fields a search hit carries for the
// next call, and the hint for filters that match nothing.
func TestSearchRowsAndHints(t *testing.T) {
	q := url.Values{"q": {"rename"}, "limit": {"10"}, "format": {"page"}, "since": {testNow.Add(-searchWindow).UTC().Format(time.RFC3339)}}
	qp := url.Values{"q": {"rename"}, "limit": {"10"}, "format": {"page"}, "since": {testNow.Add(-searchWindow).UTC().Format(time.RFC3339)}, "person": {"Bob"}}
	_, callTool := stubTools(t, map[string]any{
		"/v1/rooms?scope=all": []api.Room{},
		"/v1/search?" + q.Encode(): []api.SearchHit{{Type: "turn", ID: "t1", SessionID: "s1", Chunk: "s1/2/0", Snippet: "x",
			Owner: api.Principal{Person: "bob", DisplayName: "Bob Example"}, SessionState: api.StateBusy, MoreInSession: 3}},
		"/v1/search?" + qp.Encode(): []api.SearchHit{},
	})
	text := must(t, callTool, "barcamp_search", map[string]any{"query": "rename"})
	for _, want := range []string{`"person":"bob"`, `"session_state":"busy"`, `"more_in_session":3`} {
		if !strings.Contains(text, want) {
			t.Fatalf("search lacks %s: %s", want, text)
		}
	}
	if text := must(t, callTool, "barcamp_search", map[string]any{"query": "rename", "person": "Bob"}); !strings.Contains(text, "subject") {
		t.Fatalf("no hint: %s", text)
	}
	if text, isErr := callTool("barcamp_search", map[string]any{"query": "rename", "harness": "claude"}); !isErr {
		t.Fatalf("bad harness accepted: %s", text)
	}
}

// TestBarcampOff checks the answer while the person switched Agent
// Barcamp off.
func TestBarcampOff(t *testing.T) {
	answers := auditAnswers()
	answers["/v1/sessions/resolve?pids="] = &agent.LocalError{Status: 503, Body: api.Error{Code: "barcamp_off", Message: "off"}}
	_, callTool := stubTools(t, answers)
	if text, isErr := callTool("barcamp_post", map[string]any{"subject": "gist", "kind": "note", "session": otherID, "body": "x"}); !isErr ||
		!strings.Contains(text, "/barcamp on") {
		t.Fatalf("post while off: %q", text)
	}
}

// TestAmbiguousSessionIsNamed checks that a write tells which session it
// acted as when the process runs several.
func TestAmbiguousSessionIsNamed(t *testing.T) {
	answers := auditAnswers()
	answers["/v1/sessions/resolve?pids="] = api.HelperSession{SessionID: sessID, HarnessSessionID: "h-me", Ambiguous: true}
	_, callTool := stubTools(t, answers)
	if text := must(t, callTool, "barcamp_post", map[string]any{"subject": "gist", "kind": "note", "session": otherID, "body": "x"}); !strings.Contains(text, "acted as session "+sessID) {
		t.Fatalf("post %q", text)
	}
}
