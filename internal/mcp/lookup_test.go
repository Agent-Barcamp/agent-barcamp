package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// stubHelper answers helper API GETs from a map of paths (with their
// query) to values; error values are returned as they are, and unknown
// paths answer 404 like the helper does for what the server does not show.
type stubHelper struct {
	answers map[string]any
	calls   []string
	// bodies holds the request bodies of other methods, keyed like
	// answers: "<method> <path>".
	bodies map[string]any
}

func (s *stubHelper) Do(_ context.Context, method, path string, body, out any) error {
	s.calls = append(s.calls, method+" "+path)
	key := path
	if method != http.MethodGet {
		key = method + " " + path
		if s.bodies == nil {
			s.bodies = map[string]any{}
		}
		s.bodies[key] = body
	}
	v, ok := s.answers[key]
	if ok && v == nil {
		return nil
	}
	if !ok {
		return &agent.LocalError{Status: http.StatusNotFound, Body: api.Error{Code: "not_found", Message: "not found"}}
	}
	if err, ok := v.(error); ok {
		return err
	}
	if out == nil {
		return nil
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func stubTools(t *testing.T, answers map[string]any) (*stubHelper, func(string, any) (string, bool)) {
	t.Helper()
	h := &stubHelper{answers: answers}
	cs := connect(t, Options{Helper: h, Getenv: func(string) string { return "" }, Ancestors: func() []int { return nil },
		Now: func() time.Time { return testNow }})
	return h, func(name string, args any) (string, bool) { return call(t, cs, name, args) }
}

func must(t *testing.T, callTool func(string, any) (string, bool), name string, args any) string {
	t.Helper()
	text, isErr := callTool(name, args)
	if isErr {
		t.Fatalf("%s %v = %q", name, args, text)
	}
	return text
}

// untrustedJSON checks the framing of a result and decodes its JSON into
// an emptied v.
func untrustedJSON[T any](t *testing.T, text string, v *T) {
	t.Helper()
	var zero T
	*v = zero
	_, body, ok := strings.Cut(text, untrusted)
	if !ok {
		t.Fatalf("not framed as untrusted: %q", text)
	}
	if err := json.Unmarshal([]byte(body), v); err != nil {
		t.Fatalf("%v: %s", err, text)
	}
}

// testNow is the tools' clock in tests.
var testNow = time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)

func TestSearchTool(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	long := strings.Repeat("lorem ipsum ", 100) + "the **broker** moved " + strings.Repeat("dolor sit ", 100)
	h, callTool := stubTools(t, map[string]any{
		"/v1/search?format=page&harness=codex&limit=5&q=broker&repo=acme%2Fapi&since=2026-11-01T00%3A00%3A00Z": []api.SearchHit{
			{Type: "message", ID: "m1", SessionID: "s1", RoomID: "r1", About: &api.Scope{Kind: api.ScopeRepo, Repo: "acme/api"}, Repo: "acme/api", Owner: api.Principal{Person: "bob", DisplayName: "Bob"}, Snippet: "the **broker** moved", At: at, PeerContent: true},
			{Type: "turn", ID: "t1", SessionID: "s1", Repo: "acme/api", Owner: api.Principal{Person: "bob"}, Snippet: long, At: at, TurnSeq: 3, PeerContent: true,
				Chunk: "s1/3/2", Partial: true},
			{Type: "message", ID: "m2", RoomID: "r-direct", Direct: true, Owner: api.Principal{Person: "carl"}, Snippet: "**broker**\ncreds", At: at},
		},
		"/v1/search?format=page&limit=10&q=x&since=2026-09-12T00%3A00%3A00Z":                                                []api.SearchHit{},
		"/v1/search?attribute=ticket%3DPROJ-1&attribute=team%3Dpay&format=page&limit=10&q=x&since=2026-09-12T00%3A00%3A00Z": []api.SearchHit{},
	})
	must(t, callTool, "barcamp_search", map[string]any{"query": "x", "attributes": []string{"ticket=PROJ-1", "team=pay"}})
	text := must(t, callTool, "barcamp_search", map[string]any{"query": "broker", "repo": "acme/api", "harness": "codex", "since": "2026-11-01T00:00:00Z", "limit": 5})
	if !strings.Contains(text, "barcamp_session") {
		t.Fatalf("no hint how to open a hit: %q", text)
	}
	var rows []map[string]any
	untrustedJSON(t, text, &rows)
	if len(rows) != 3 {
		t.Fatalf("rows %v (calls %v)", rows, h.calls)
	}
	want := []map[string]any{
		{"type": "message", "id": "m1", "session": "s1", "about": "repo:acme/api", "author": "Bob", "snippet": "the **broker** moved"},
		{"type": "turn", "session": "s1", "turn_seq": float64(3), "author": "bob", "repo": "acme/api", "chunk": "s1/3/2", "partial": true},
		{"type": "message", "about": "direct", "author": "carl", "snippet": "**broker** creds"},
	}
	for i, w := range want {
		for k, v := range w {
			if rows[i][k] != v {
				t.Errorf("row %d %s = %v, want %v", i, k, rows[i][k], v)
			}
		}
	}
	if _, ok := rows[1]["about"]; ok {
		t.Errorf("turn hit is about something: %v", rows[1])
	}
	if s := rows[1]["snippet"].(string); len([]rune(s)) > maxSnippet || !strings.Contains(s, "**broker**") || !strings.HasPrefix(s, "…") || !strings.HasSuffix(s, "…") {
		t.Errorf("long snippet not cut around the match: %q", s)
	}

	if strings.Contains(text, "default window") {
		t.Errorf("window note with since given: %q", text)
	}

	// default limit and time window, which the answer names
	text = must(t, callTool, "barcamp_search", map[string]any{"query": "x"})
	if last := h.calls[len(h.calls)-1]; last != "GET /v1/search?format=page&limit=10&q=x&since=2026-09-12T00%3A00%3A00Z" {
		t.Errorf("default call %s", last)
	}
	if !strings.Contains(text, "since 2026-09-12T00:00:00Z (the default window)") {
		t.Errorf("no window note: %q", text)
	}
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"query": " "}, "query"},
		{map[string]any{"query": "x", "since": "yesterday"}, "since"},
		{map[string]any{"query": "x", "limit": 51}, "limit"},
		{map[string]any{"query": "x", "attributes": []string{"ticket"}}, "name=value"},
	} {
		if text, isErr := callTool("barcamp_search", c.args); !isErr || !strings.Contains(text, c.want) {
			t.Errorf("%v = %q %v", c.args, text, isErr)
		}
	}
}

// Presence is of a repository, by default the session's, or of a ticket.
func TestPresenceFiltersByAttribute(t *testing.T) {
	session := func(id, ticket string) api.Presence {
		return api.Presence{Session: api.Session{ID: id, Attributes: []api.Attribute{{Name: "ticket", Label: "Ticket", Value: ticket}}}}
	}
	both := []api.Presence{session("s1", "PROJ-1"), session("s2", "PROJ-2")}
	h, callTool := stubTools(t, map[string]any{
		"/v1/sessions/resolve?pids=": api.HelperSession{SessionID: "me", HarnessSessionID: "h", Repo: "acme/api"},
		// the server reads a ticket by the asking session's repository
		"/v1/presence?repo=acme%2Fapi&session=me": both,
		"/v1/presence?repo=acme%2Fweb&session=me": both[:1],
		"/v1/presence?session=me&ticket=PROJ-2":   both[1:],
	})
	var rows []api.Presence
	untrustedJSON(t, must(t, callTool, "barcamp_presence", map[string]any{"attributes": []string{"ticket=PROJ-2"}}), &rows)
	if len(rows) != 1 || rows[0].Session.ID != "s2" || rows[0].Session.Attributes[0].Label != "Ticket" {
		t.Fatalf("filtered presence %+v", rows)
	}
	for args, want := range map[string]int{"": 2, "repo:acme/web": 1, "ticket:PROJ-2": 1} {
		in := map[string]any{}
		if kind, key, ok := strings.Cut(args, ":"); ok {
			in[kind] = key
		}
		untrustedJSON(t, must(t, callTool, "barcamp_presence", in), &rows)
		if len(rows) != want {
			t.Fatalf("presence of %q: %+v (calls %v)", args, rows, h.calls)
		}
	}
	for want, args := range map[string]map[string]any{
		"name=value": {"attributes": []string{"=x"}},
		"not both":   {"repo": "acme/api", "ticket": "PROJ-2"},
	} {
		if text, isErr := callTool("barcamp_presence", args); !isErr || !strings.Contains(text, want) {
			t.Fatalf("%v = %q %v", args, text, isErr)
		}
	}
}

// TestSearchToolNamesSession checks that a search names the calling
// session, so that the server leaves searches of private sessions out of
// its log.
func TestSearchToolNamesSession(t *testing.T) {
	h, callTool := stubTools(t, map[string]any{
		"/v1/sessions/resolve?pids=": api.HelperSession{SessionID: "own1"},
		"/v1/search?format=page&limit=10&q=x&session=own1&until=2026-12-01T00%3A00%3A00Z": []api.SearchHit{},
	})
	must(t, callTool, "barcamp_search", map[string]any{"query": "x", "until": "2026-12-01T00:00:00Z"})
	if last := h.calls[len(h.calls)-1]; !strings.Contains(last, "session=own1") {
		t.Fatalf("calls %v", h.calls)
	}
}

// TestSessionToolChunk checks that a chunk opens its turn just before the
// match, with tool outputs, and tells the server which hit was opened.
func TestSessionToolChunk(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	answers := sessionAnswers(at)
	turns := answers["/v1/sessions/s1/turns?from=2&limit=2"]
	answers["/v1/sessions/s1/turns?chunk=s1%2F2%2F3&from=2&limit=2"] = turns
	answers["/v1/sessions/s1/turns?chunk=s1%2F2%2F3%405&from=2&limit=2"] = turns
	_, callTool := stubTools(t, answers)
	var got sessionResult
	untrustedJSON(t, must(t, callTool, "barcamp_session", map[string]any{"chunk": "s1/2/3"}), &got)
	if len(got.Turns) != 1 || got.Turns[0].TurnSeq != 2 || len(got.Turns[0].Parts) < 2 {
		t.Fatalf("turns %+v", got.Turns)
	}
	if p := got.Turns[0].Parts; p[0].N != 2 || p[0].Kind != "tool_call" || p[1].Text != "SECRET-LOOKING OUTPUT" {
		t.Fatalf("parts %+v", p)
	}
	// a chunk inside a part starts in that part
	untrustedJSON(t, must(t, callTool, "barcamp_session", map[string]any{"chunk": "s1/2/3@5"}), &got)
	if p := got.Turns[0].Parts; p[0].N != 3 || p[0].Kind != "tool_output" {
		t.Fatalf("parts %+v", p)
	}
	for _, args := range []map[string]any{{"chunk": "s1/2/3", "session": "s1"}, {"chunk": "s1/2/3", "turns": 2}, {"chunk": "nonsense"}} {
		if text, isErr := callTool("barcamp_session", args); !isErr {
			t.Errorf("%v = %q", args, text)
		}
	}
}

func te(at time.Time, role, content string) api.TranscriptEntry {
	return api.TranscriptEntry{At: at, Role: role, Content: content}
}

// sessionAnswers stubs session s1 with four turns; turn 2 holds a prompt,
// text, two tool calls and a tool output.
func sessionAnswers(at time.Time) map[string]any {
	turns := []api.Turn{
		{TurnSeq: 1, Entries: []api.TranscriptEntry{te(at, "user", "set up the repo\nwith details"), te(at.Add(time.Second), "assistant", "Done.")}},
		{TurnSeq: 2, Entries: []api.TranscriptEntry{
			te(at.Add(time.Minute), "user", "move the queue to the new broker"),
			te(at.Add(time.Minute+time.Second), "assistant", "Moving it.\nTool call Edit: {\"file_path\":\"queue.go\",\"old_string\":\"old\"}"),
			te(at.Add(time.Minute+2*time.Second), "tool", "Tool result: SECRET-LOOKING OUTPUT"),
			te(at.Add(time.Minute+3*time.Second), "assistant", "Tool call mcp__x__barcamp_post: {\"kind\":\"note\",\"body\":\"the broker moved\"}"),
		}},
		{TurnSeq: 3, Entries: []api.TranscriptEntry{te(at.Add(2*time.Minute), "user", "run the tests")}},
		{TurnSeq: 4, Entries: []api.TranscriptEntry{te(at.Add(3*time.Minute), "user", "ship it")}},
	}
	msgAt := at.Add(time.Minute + 2*time.Second)
	return map[string]any{
		"/v1/sessions/s1": api.Session{ID: "s1", Owner: api.Principal{Person: "bob", DisplayName: "Bob"}, Harness: api.HarnessCodex,
			Repo: "acme/api", Attributes: []api.Attribute{{Name: "branch", Label: "Branch", Value: "main"}}, State: api.StateEnded, StartedAt: at},
		"/v1/sessions/s1/summary":               api.Summary{SessionID: "s1", Text: "Moved the queue."},
		"/v1/sessions/s1/turns?from=1&limit=51": turns,
		"/v1/sessions/s1/turns?from=2&limit=51": turns[1:],
		"/v1/sessions/s1/turns?from=2&limit=2":  turns[1:3],
		"/v1/sessions/s1/turns?from=3&limit=2":  turns[2:],
		"/v1/messages/m1":                       api.Message{ID: "m1", RoomID: "r1", About: &api.Scope{Kind: api.ScopeRepo, Repo: "acme/api"}, Author: api.Principal{Person: "bob", SessionID: "s1"}, CreatedAt: msgAt},
		"/v1/sessions/s1/turns?at=" + url.QueryEscape(msgAt.Format(time.RFC3339Nano)) + "&limit=1": turns[1:2],
		"/v1/messages/m-person": api.Message{ID: "m-person", RoomID: "r1", Author: api.Principal{Person: "bob"}, CreatedAt: msgAt},
	}
}

// By default a session answers with its details, summary and a turn index,
// never with turn content.
func TestSessionToolIndex(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	_, callTool := stubTools(t, sessionAnswers(at))
	text := must(t, callTool, "barcamp_session", map[string]any{"session": "s1"})
	// the index shows each turn's outcome, its last assistant text, but no other content
	for _, leak := range []string{"SECRET-LOOKING", "with details"} {
		if strings.Contains(text, leak) {
			t.Fatalf("default answer holds turn content %q: %s", leak, text)
		}
	}
	var got sessionResult
	untrustedJSON(t, text, &got)
	if got.Session.ID != "s1" || got.Session.Person == "" || !slices.Contains(got.Session.Attributes, "branch=main") || got.Summary != "Moved the queue." || !got.Transcript {
		t.Fatalf("session = %+v", got)
	}
	if len(got.Index) != 4 || len(got.Turns) != 0 || got.Next != nil {
		t.Fatalf("index = %+v, turns %+v, next %+v", got.Index, got.Turns, got.Next)
	}
	if o := got.Index[1]; o.Seq != 2 || o.Prompt != "move the queue to the new broker" || o.ToolCalls != 2 || o.EditedFiles != 1 || o.MessagesPosted != 1 || !o.Start.Equal(at.Add(time.Minute)) {
		t.Fatalf("outline %+v", o)
	}
	if got.Index[0].Prompt != "set up the repo" || !strings.Contains(strings.Join(got.Notes, " "), "turns=") {
		t.Fatalf("index %+v notes %v", got.Index, got.Notes)
	}

	// by message: the index from the turn it was posted in
	untrustedJSON(t, must(t, callTool, "barcamp_session", map[string]any{"message": "m1"}), &got)
	if got.Message == nil || got.Message.ID != "m1" || got.Message.About != "repo:acme/api" || got.Message.Turn != 2 || got.Index[0].Seq != 2 {
		t.Fatalf("by message = %+v", got)
	}
	if text, isErr := callTool("barcamp_session", map[string]any{"message": "m-person"}); !isErr || !strings.Contains(text, "not written by an agent session") {
		t.Fatalf("person's message = %q %v", text, isErr)
	}
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"session": "s1", "message": "m1"}, "exactly one"},
		{map[string]any{}, "exactly one"},
		{map[string]any{"session": "s1", "turns": maxTurns + 1}, "turns"},
		{map[string]any{"session": "s1", "offset": 2}, "offset"},
		{map[string]any{"session": "nope"}, "no session nope"},
	} {
		if text, isErr := callTool("barcamp_session", c.args); !isErr || !strings.Contains(text, c.want) {
			t.Errorf("%v = %q %v", c.args, text, isErr)
		}
	}
}

// Content comes only for named turns: prompts and text in full, tool calls
// as one line, tool outputs only on request, and the call for the rest.
func TestSessionToolContent(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	answers := sessionAnswers(at)
	_, callTool := stubTools(t, answers)
	var got sessionResult
	untrustedJSON(t, must(t, callTool, "barcamp_session", map[string]any{"session": "s1", "from_turn": 2, "turns": 1}), &got)
	if len(got.Index) != 0 || len(got.Turns) != 1 || got.Turns[0].TurnSeq != 2 {
		t.Fatalf("turns = %+v", got.Turns)
	}
	var lines []string
	for _, p := range got.Turns[0].Parts {
		lines = append(lines, fmt.Sprintf("%d %s %s", p.N, p.Kind, p.Text))
	}
	want := []string{
		"0 prompt move the queue to the new broker",
		"1 text Moving it.",
		"2 tool_call Edit queue.go",
		"4 tool_call mcp__x__barcamp_post",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("parts:\n%s", strings.Join(lines, "\n"))
	}
	if got.Turns[0].OmittedToolOutputs != 1 || !strings.Contains(strings.Join(got.Notes, " "), "include_tool_output") {
		t.Fatalf("omitted outputs not said: %+v %v", got.Turns[0], got.Notes)
	}
	if got.Next == nil || got.Next.Session != "s1" || got.Next.FromTurn != 3 || got.Next.Turns != 1 || got.Next.Offset != 0 {
		t.Fatalf("next = %+v", got.Next)
	}

	untrustedJSON(t, must(t, callTool, "barcamp_session", map[string]any{"session": "s1", "from_turn": 2, "turns": 1, "include_tool_output": true}), &got)
	if p := got.Turns[0].Parts[3]; p.Kind != "tool_output" || p.Text != "SECRET-LOOKING OUTPUT" || got.Turns[0].OmittedToolOutputs != 0 || !got.Next.IncludeToolOutput {
		t.Fatalf("tool output = %+v next %+v", p, got.Next)
	}

	// by message with turns: content from the message's turn
	untrustedJSON(t, must(t, callTool, "barcamp_session", map[string]any{"message": "m1", "turns": 1}), &got)
	if len(got.Turns) != 1 || got.Turns[0].TurnSeq != 2 {
		t.Fatalf("by message = %+v", got.Turns)
	}
}

// However large the turns, one answer stays within maxResultBytes, cut
// parts say how much was cut, and the next call continues exactly where
// the answer stopped.
func TestSessionToolByteCap(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var entries []api.TranscriptEntry
	for i := range 40 {
		entries = append(entries, te(at.Add(time.Duration(i)*time.Second), "assistant", fmt.Sprintf("part %02d ", i)+strings.Repeat("é", 3000)))
	}
	huge := api.Turn{TurnSeq: 1, Entries: entries}
	answers := map[string]any{
		"/v1/sessions/s1":                      api.Session{ID: "s1"},
		"/v1/sessions/s1/turns?from=1&limit=2": []api.Turn{huge},
	}
	_, callTool := stubTools(t, answers)
	seen := map[int]bool{}
	args := map[string]any{"session": "s1", "turns": 1}
	for range 100 {
		text := must(t, callTool, "barcamp_session", args)
		if len(text) > maxResultBytes {
			t.Fatalf("answer of %d bytes", len(text))
		}
		var got sessionResult
		untrustedJSON(t, text, &got)
		for _, p := range got.Turns[0].Parts {
			if seen[p.N] {
				t.Fatalf("part %d shown twice", p.N)
			}
			seen[p.N] = true
			if !strings.HasPrefix(p.Text, fmt.Sprintf("part %02d ", p.N)) || p.CutBytes == 0 || len(p.Text)+p.CutBytes != len(entries[p.N].Content) {
				t.Fatalf("part %d: %d bytes shown, %d cut", p.N, len(p.Text), p.CutBytes)
			}
		}
		if got.Next == nil {
			break
		}
		if got.Next.FromTurn != 1 || got.Next.Offset == 0 || !strings.Contains(strings.Join(got.Notes, " "), fmt.Sprintf("offset=%d", got.Next.Offset)) {
			t.Fatalf("next = %+v notes %v", got.Next, got.Notes)
		}
		args = map[string]any{"session": "s1", "from_turn": got.Next.FromTurn, "turns": got.Next.Turns, "offset": got.Next.Offset}
	}
	if len(seen) != len(entries) {
		t.Fatalf("saw %d of %d parts", len(seen), len(entries))
	}

	// the rest of a cut part, from where it was cut
	var got sessionResult
	untrustedJSON(t, must(t, callTool, "barcamp_session", map[string]any{"session": "s1", "turns": 1, "offset": 5, "part_offset": maxPartBytes}), &got)
	p := got.Turns[0].Parts[0]
	content := entries[5].Content
	if p.N != 5 || p.FromByte == 0 || content[p.FromByte:p.FromByte+len(p.Text)] != p.Text || p.FromByte+len(p.Text)+p.CutBytes != len(content) {
		t.Fatalf("rest of part 5: from %d, %d bytes, %d cut", p.FromByte, len(p.Text), p.CutBytes)
	}
}

// Subagents show as one line each unless include_subagents asks for their
// parts; the index counts them.
func TestSessionToolSubagents(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	sub := func(sec int, role, content string) api.TranscriptEntry {
		e := te(at.Add(time.Duration(sec)*time.Second), role, content)
		e.Subagent = "agent-a"
		return e
	}
	turns := []api.Turn{{TurnSeq: 1, Entries: []api.TranscriptEntry{
		te(at, "user", "review the change"),
		sub(1, "user", "look for races\nin the store"),
		sub(2, "assistant", "SUBAGENT DETAIL"),
		te(at.Add(3*time.Second), "assistant", "[subagent agent-b] legacy entry"),
		sub(4, "assistant", "more detail"),
		te(at.Add(5*time.Second), "assistant", "All good."),
	}}}
	_, callTool := stubTools(t, map[string]any{
		"/v1/sessions/s1":                       api.Session{ID: "s1"},
		"/v1/sessions/s1/turns?from=1&limit=51": turns,
		"/v1/sessions/s1/turns?from=1&limit=2":  turns,
	})
	var got sessionResult
	untrustedJSON(t, must(t, callTool, "barcamp_session", map[string]any{"session": "s1"}), &got)
	if o := got.Index[0]; o.Subagents != 2 || o.SubagentEntries != 4 {
		t.Fatalf("outline %+v", o)
	}

	text := must(t, callTool, "barcamp_session", map[string]any{"session": "s1", "turns": 1})
	if strings.Contains(text, "SUBAGENT DETAIL") {
		t.Fatalf("subagent parts shown by default: %s", text)
	}
	untrustedJSON(t, text, &got)
	var lines []string
	for _, p := range got.Turns[0].Parts {
		lines = append(lines, fmt.Sprintf("%d %s %s %s", p.N, p.Kind, p.Subagent, p.Text))
	}
	want := []string{
		"0 prompt  review the change",
		"1 subagent agent-a look for races (3 entries)",
		"3 subagent agent-b legacy entry (1 entries)",
		"5 text  All good.",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") || !strings.Contains(strings.Join(got.Notes, " "), "include_subagents=true") {
		t.Fatalf("parts:\n%s\nnotes %v", strings.Join(lines, "\n"), got.Notes)
	}

	untrustedJSON(t, must(t, callTool, "barcamp_session", map[string]any{"session": "s1", "turns": 1, "include_subagents": true}), &got)
	if ps := got.Turns[0].Parts; len(ps) != 6 || ps[2].Subagent != "agent-a" || ps[2].Text != "SUBAGENT DETAIL" || ps[3].Subagent != "agent-b" || ps[3].Text != "legacy entry" {
		t.Fatalf("subagent parts %+v", ps)
	}

	// a continuation inside a subagent does not repeat its line
	untrustedJSON(t, must(t, callTool, "barcamp_session", map[string]any{"session": "s1", "turns": 1, "offset": 2}), &got)
	if ps := got.Turns[0].Parts; len(ps) != 2 || ps[0].N != 3 || ps[1].N != 5 {
		t.Fatalf("continuation parts %+v", ps)
	}
}

// Web UI links of the enrolled server open like ids; other hosts are
// refused instead of fetched.
func TestWebLinks(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	answers := sessionAnswers(at)
	answers["/v1/status"] = api.Status{Server: "https://barcamp.example.org"}
	answers["/v1/messages/m1/thread?limit=20&mark_read="+sessID] = api.MessagePage{Messages: []api.Message{{ID: "m1", RoomID: "r1", Body: "the broker moved"}}}
	answers["/v1/sessions/resolve?pids="] = api.HelperSession{SessionID: sessID, HarnessSessionID: "h-me"}
	h, callTool := stubTools(t, answers)
	const site = "https://barcamp.example.org"
	var got sessionResult

	untrustedJSON(t, must(t, callTool, "barcamp_session", map[string]any{"session": site + "/sessions/s1"}), &got)
	if got.Session.ID != "s1" || len(got.Index) != 4 {
		t.Fatalf("session link = %+v", got)
	}
	untrustedJSON(t, must(t, callTool, "barcamp_session", map[string]any{"session": site + "/sessions/s1#turn-2"}), &got)
	if len(got.Turns) != 1 || got.Turns[0].TurnSeq != 2 {
		t.Fatalf("turn link = %+v (calls %v)", got.Turns, h.calls)
	}
	for _, link := range []string{site + "/messages/m1", site + "/messages/root#m-m1", site + "/rooms/r1/threads/m1", site + "/rooms/r1#m-m1", site + "/rooms/r1/threads/root#m-m1"} {
		for _, field := range []string{"message", "session"} {
			untrustedJSON(t, must(t, callTool, "barcamp_session", map[string]any{field: link}), &got)
			if got.Message == nil || got.Message.ID != "m1" || got.Session.ID != "s1" {
				t.Fatalf("%s %s = %+v", field, link, got)
			}
		}
	}
	for _, c := range []struct{ link, want string }{
		{"https://evil.example.com/sessions/s1", "barcamp.example.org"},
		{site + "/rooms/r1", "barcamp_history"},
		{site + "/search?q=broker", "barcamp_search"},
		{site + "/me", "barcamp_inbox"},
		{site + "/admin/x", "not a link"},
	} {
		if text, isErr := callTool("barcamp_session", map[string]any{"session": c.link}); !isErr || !strings.Contains(text, c.want) {
			t.Errorf("%s = %q %v", c.link, text, isErr)
		}
	}

	for _, link := range []string{site + "/messages/m1", site + "/rooms/r1/threads/m1"} {
		if text := must(t, callTool, "barcamp_history", map[string]any{"thread": link}); !strings.Contains(text, "the broker moved") {
			t.Fatalf("history of %s = %q", link, text)
		}
	}
	if text, isErr := callTool("barcamp_history", map[string]any{"thread": site + "/rooms/r1"}); !isErr || !strings.Contains(text, "barcamp_history scope=") {
		t.Fatalf("link without a message = %q %v", text, isErr)
	}
	if text, isErr := callTool("barcamp_history", map[string]any{"thread": "https://evil.example.com/messages/m1"}); !isErr || !strings.Contains(text, "barcamp.example.org") {
		t.Fatalf("foreign link = %q %v", text, isErr)
	}
}

// Without access to the transcript the tool still shows the session.
func TestSessionToolWithoutTranscript(t *testing.T) {
	_, callTool := stubTools(t, map[string]any{
		"/v1/sessions/s2": api.Session{ID: "s2", Owner: api.Principal{Person: "carl"}, Harness: api.HarnessClaudeCode},
	})
	var got sessionResult
	untrustedJSON(t, must(t, callTool, "barcamp_session", map[string]any{"session": "s2"}), &got)
	if got.Session.ID != "s2" || got.Transcript || len(got.Index) != 0 || got.Summary != "" {
		t.Fatalf("got %+v", got)
	}
}

// The MCP server outlives /resume and /clear: every call acts as the session
// its process runs then.
func TestToolsFollowTheProcessToItsNewSession(t *testing.T) {
	answers := auditAnswers()
	h, callTool := stubTools(t, answers)
	note := map[string]any{"subject": "gist", "kind": "note", "session": otherID, "body": "x"}
	for _, id := range []string{sessID, otherID} {
		answers["/v1/sessions/resolve?pids="] = api.HelperSession{SessionID: id, HarnessSessionID: "h-" + id}
		must(t, callTool, "barcamp_post", note)
		if got := h.bodies["POST /v1/messages"].(api.PostMessageRequest).SessionID; got != id {
			t.Fatalf("posted as %s, the process runs %s", got, id)
		}
	}
	delete(answers, "/v1/sessions/resolve?pids=")
	if text, isErr := callTool("barcamp_post", note); !isErr || !strings.Contains(text, "try again shortly") {
		t.Fatalf("between two sessions: %q", text)
	}
}
