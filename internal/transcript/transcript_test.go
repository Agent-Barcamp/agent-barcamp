package transcript

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func entry(sec int, role, content string) api.TranscriptEntry {
	return api.TranscriptEntry{At: t0.Add(time.Duration(sec) * time.Second), Role: role, Content: content}
}

func TestParts(t *testing.T) {
	parts := Parts([]api.TranscriptEntry{
		entry(0, "user", "fix the login bug\nin auth.go"),
		entry(1, "assistant", "Thinking: look at auth.go\nfirst\nTool call Read: {\"file_path\":\"auth.go\"}"),
		entry(2, "tool", "Tool result: package auth\nfunc Login()"),
		entry(3, "assistant", "Found it.\nTool call Edit: {\"file_path\":\"auth.go\",\"old_string\":\"a\"}\nTool call shell: go test ./..."),
		entry(4, "tool", "Tool error: exit 1"),
		entry(5, "assistant", "Web search: oauth pkce"),
		entry(6, "system", "Conversation compacted."),
	})
	var got []string
	for _, p := range parts {
		got = append(got, string(p.Kind)+"|"+p.Tool+"|"+p.Text)
	}
	want := []string{
		"prompt||fix the login bug\nin auth.go",
		"thinking||look at auth.go\nfirst",
		"tool_call|Read|{\"file_path\":\"auth.go\"}",
		"tool_output||package auth\nfunc Login()",
		"text||Found it.",
		"tool_call|Edit|{\"file_path\":\"auth.go\",\"old_string\":\"a\"}",
		"tool_call|shell|go test ./...",
		"tool_output||error: exit 1",
		"tool_call|web_search|oauth pkce",
		"system||Conversation compacted.",
	}
	if strings.Join(got, "\n---\n") != strings.Join(want, "\n---\n") {
		t.Fatalf("parts:\n%s", strings.Join(got, "\n---\n"))
	}
	if !parts[3].At.Equal(t0.Add(2 * time.Second)) {
		t.Fatalf("part time %v", parts[3].At)
	}
}

func TestCallSummary(t *testing.T) {
	for _, c := range []struct{ tool, args, want string }{
		{"Edit", `{"file_path":"internal/auth.go","old_string":"x"}`, "Edit internal/auth.go"},
		{"Bash", `{"command":"go test ./...\ngo vet ./...","description":"run tests"}`, "Bash go test ./... ⏎ go vet ./..."},
		{"shell", "ls -la", "shell ls -la"},
		{"Grep", `{"pattern":"TODO","path":"."}`, "Grep TODO"},
		{"mcp__x__barcamp_post", `{"kind":"note","body":"hi"}`, "mcp__x__barcamp_post"},
		{"Read", `{"file_path":"` + strings.Repeat("a", 200) + `"}`, "Read " + strings.Repeat("a", maxSummary-len("Read ")-1) + "…"},
	} {
		if got := (Part{Kind: ToolCall, Tool: c.tool, Text: c.args}).Summary(); got != c.want {
			t.Errorf("%s %s: %q, want %q", c.tool, c.args, got, c.want)
		}
	}
}

func TestOutline(t *testing.T) {
	turn := api.Turn{TurnSeq: 4, Entries: []api.TranscriptEntry{
		entry(0, "user", strings.Repeat("refactor the session store ", 10)+"\nsecond line"),
		entry(10, "assistant", "Tool call Edit: {\"file_path\":\"a.go\"}\nTool call Write: {\"file_path\":\"b.go\"}\nTool call Edit: {\"file_path\":\"a.go\"}"),
		entry(20, "assistant", "Tool call apply_patch: \"*** Begin Patch\\n*** Update File: c.go\\n@@\\n*** Add File: d.go\\n\""),
		entry(30, "assistant", "Tool call mcp__plugin_agent-barcamp_agent-barcamp__barcamp_post: {\"kind\":\"warning\"}"),
		entry(95, "assistant", "Done."),
	}}
	o := OutlineOf(turn)
	if o.Seq != 4 || !o.Start.Equal(t0) || o.Duration != 95*time.Second || o.ToolCalls != 5 || o.EditedFiles != 4 || o.MessagesPosted != 1 {
		t.Fatalf("outline %+v", o)
	}
	if len([]rune(o.Prompt)) != maxPromptLine || !strings.HasPrefix(o.Prompt, "refactor the session store") || !strings.HasSuffix(o.Prompt, "…") {
		t.Fatalf("prompt line %q", o.Prompt)
	}
	if OutlineOf(api.Turn{TurnSeq: 1}).Prompt != "" {
		t.Fatal("empty turn has a prompt")
	}
}

// Subagents are counted in the outline and marked in the parts, for
// entries with the Subagent field and for older ones with the marker in
// their content.
func TestSubagents(t *testing.T) {
	turn := api.Turn{TurnSeq: 2, Entries: []api.TranscriptEntry{
		entry(0, "user", "review the change"),
		{At: t0.Add(time.Second), Role: "user", Content: "look for races\nin the store", Subagent: "agent-a"},
		{At: t0.Add(2 * time.Second), Role: "assistant", Content: "Tool call Edit: {\"file_path\":\"x.go\"}", Subagent: "agent-a"},
		entry(3, "user", "[subagent agent-b] check the docs"),
		entry(4, "assistant", "[subagent agent-b] fine"),
		{At: t0.Add(5 * time.Second), Role: "assistant", Content: "done", Subagent: "agent-a"},
		entry(6, "assistant", "All good."),
	}}
	o := OutlineOf(turn)
	if o.Prompt != "review the change" || o.Subagents != 2 || o.SubagentEntries != 5 || o.EditedFiles != 1 {
		t.Fatalf("outline %+v", o)
	}
	subs := SubagentsOf(turn.Entries)
	if len(subs) != 2 || subs[0] != (Subagent{ID: "agent-a", Entries: 3, FirstLine: "look for races"}) || subs[1] != (Subagent{ID: "agent-b", Entries: 2, FirstLine: "check the docs"}) {
		t.Fatalf("subagents %+v", subs)
	}
	parts := Parts(turn.Entries)
	if parts[1].Subagent != "agent-a" || parts[2].Subagent != "agent-a" || parts[2].Kind != ToolCall || parts[3].Subagent != "agent-b" || parts[3].Text != "check the docs" || parts[6].Subagent != "" {
		t.Fatalf("parts %+v", parts)
	}
}

// Prose keeps what people and agents wrote, also next to a tool call in the
// same entry, and marks a subagent's entry the same way for both forms.
func TestProse(t *testing.T) {
	got := Prose([]api.TranscriptEntry{
		entry(0, "user", "review the change"),
		entry(1, "assistant", "Thinking: look first\nTool call Bash: {\"command\":\"ls\"}\nmore arguments"),
		entry(2, "tool", "Tool result: a.go\nb.go"),
		entry(3, "tool", "output without a prefix"),
		entry(4, "assistant", "[subagent agent-b] fine\nand done\nTool error: exit 1"),
		entry(5, "assistant", "Web search: races"),
		entry(6, "system", "context compacted"),
	})
	var lines []string
	for _, e := range got {
		lines = append(lines, e.Role+"|"+e.Subagent+"|"+e.Content)
	}
	want := []string{"user||review the change", "assistant||Thinking: look first", "assistant|agent-b|fine\nand done", "system||context compacted"}
	if !slices.Equal(lines, want) {
		t.Fatalf("Prose = %q, want %q", lines, want)
	}
}

func TestCut(t *testing.T) {
	s := strings.Repeat("é", 10) // 20 bytes
	got, cut := Cut(s, 5)
	if got != "éé" || cut != 16 {
		t.Fatalf("Cut = %q, %d", got, cut)
	}
	if got, cut := Cut("short", 10); got != "short" || cut != 0 {
		t.Fatalf("Cut short = %q, %d", got, cut)
	}
}
