package capture

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

var t0 = time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC)

func at(sec int) string { return t0.Add(time.Duration(sec) * time.Second).Format(time.RFC3339Nano) }

func writeLines(t *testing.T, path string, appendTo bool, records ...any) {
	t.Helper()
	flag := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if appendTo {
		flag = os.O_CREATE | os.O_WRONLY | os.O_APPEND
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, flag, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, r := range records {
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(append(data, '\n')); err != nil {
			t.Fatal(err)
		}
	}
}

func cUser(id string, sec int, text string) map[string]any {
	return map[string]any{"type": "user", "uuid": id, "timestamp": at(sec), "message": map[string]any{"role": "user", "content": text}}
}

func cAssistant(id string, sec int, blocks ...map[string]any) map[string]any {
	return map[string]any{"type": "assistant", "uuid": id, "timestamp": at(sec), "message": map[string]any{"role": "assistant", "content": blocks}}
}

func cToolResult(id string, sec int, content string) map[string]any {
	return map[string]any{"type": "user", "uuid": id, "timestamp": at(sec), "toolUseResult": map[string]any{},
		"message": map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result", "tool_use_id": "t", "content": content}}}}
}

func cEnd(id string, sec int) map[string]any {
	return map[string]any{"type": "system", "subtype": "turn_duration", "uuid": id, "timestamp": at(sec)}
}

func keys(entries []Entry) string {
	var k []string
	for _, e := range entries {
		k = append(k, e.Key)
	}
	return strings.Join(k, ",")
}

func TestReadClaudeFollowsKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s1.jsonl")
	writeLines(t, path, false,
		map[string]any{"type": "permission-mode", "permissionMode": "default"},
		cUser("u1", 0, "fix the login bug"),
		cAssistant("a1", 1, map[string]any{"type": "thinking", "thinking": "look at auth.go"}, map[string]any{"type": "tool_use", "name": "Read", "input": map[string]any{"file_path": "auth.go"}}),
		cToolResult("r1", 2, "package auth"),
		cAssistant("a2", 3, map[string]any{"type": "text", "text": "Fixed."}),
		cEnd("e1", 4),
	)
	var cur Cursor
	got, err := ReadClaude(path, &cur, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if keys(got) != "u1,a1,r1,a2,e1" {
		t.Fatalf("keys = %s", keys(got))
	}
	if !got[0].Start || got[0].Role != "user" || got[0].Content != "fix the login bug" || !got[0].At.Equal(t0) {
		t.Fatalf("prompt = %+v", got[0])
	}
	if got[1].Content != "Thinking: look at auth.go\nTool call Read: {\"file_path\":\"auth.go\"}" || got[1].Start {
		t.Fatalf("assistant = %q", got[1].Content)
	}
	if got[2].Role != "tool" || got[2].Content != "Tool result: package auth" || got[2].Start {
		t.Fatalf("tool result = %+v", got[2])
	}
	if !got[4].End || got[4].Content != "" {
		t.Fatalf("end = %+v", got[4])
	}

	// nothing new, nothing returned
	if got, _ := ReadClaude(path, &cur, Options{}); len(got) != 0 {
		t.Fatalf("second read = %s", keys(got))
	}
	// a half-written line waits for its newline
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	data, _ := json.Marshal(cUser("u2", 10, "and the logout bug"))
	_, _ = f.Write(data[:20])
	if got, _ := ReadClaude(path, &cur, Options{}); len(got) != 0 {
		t.Fatalf("half line read = %s", keys(got))
	}
	_, _ = f.Write(append(data[20:], '\n'))
	f.Close()
	if got, _ := ReadClaude(path, &cur, Options{}); keys(got) != "u2" {
		t.Fatalf("completed line = %s", keys(got))
	}

	// Claude Code replaces the file: the old copy is set aside and the new
	// file repeats part of the history in another layout
	if err := os.Rename(path, path+".superseded-20261210"); err != nil {
		t.Fatal(err)
	}
	writeLines(t, path+".superseded-20261210", true, cAssistant("a3", 11, map[string]any{"type": "text", "text": "late line of the old file"}))
	writeLines(t, path, false,
		map[string]any{"type": "summary", "summary": "x"},
		cUser("u1", 0, "fix the login bug"),
		cUser("u2", 10, "and the logout bug"),
		cAssistant("a4", 12, map[string]any{"type": "text", "text": "Both fixed."}),
	)
	got, err = ReadClaude(path, &cur, Options{})
	if err != nil || keys(got) != "a3,a4" {
		t.Fatalf("after replacement = %s, %v", keys(got), err)
	}
}

func TestReadClaudeSubagentsAndSpecialRecords(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s2.jsonl")
	writeLines(t, path, false,
		cUser("u1", 0, "review the change"),
		cAssistant("a1", 1, map[string]any{"type": "tool_use", "name": "Task", "input": map[string]any{"prompt": "review"}}),
		cToolResult("r1", 9, "looks fine"),
		cUser("p1", 10, "[barcamp:msg:42] from bob: please wait"),
		map[string]any{"type": "user", "uuid": "m1", "isMeta": true, "timestamp": at(11), "message": map[string]any{"role": "user", "content": "caveat"}},
		map[string]any{"type": "system", "subtype": "compact_boundary", "uuid": "c1", "timestamp": at(12)},
		map[string]any{"type": "user", "uuid": "c2", "isCompactSummary": true, "timestamp": at(12), "message": map[string]any{"role": "user", "content": "we reviewed"}},
	)
	writeLines(t, filepath.Join(dir, "s2", "subagents", "agent-x1.jsonl"), false,
		map[string]any{"type": "fork-context-ref", "agentId": "x1"},
		cUser("s1", 2, "review"),
		cAssistant("s2", 5, map[string]any{"type": "text", "text": "no findings"}),
	)
	var cur Cursor
	got, err := ReadClaude(path, &cur, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if keys(got) != "u1,a1,s1,s2,r1,p1,m1,c1,c2" {
		t.Fatalf("keys = %s", keys(got))
	}
	byKey := map[string]Entry{}
	for _, e := range got {
		byKey[e.Key] = e
	}
	if e := byKey["s1"]; e.Start || e.Subagent != "agent-x1" || e.Content != "review" {
		t.Fatalf("subagent prompt = %+v", e)
	}
	if e := byKey["p1"]; e.Start || e.Role != "user" {
		t.Fatalf("peer message = %+v", e)
	}
	if e := byKey["m1"]; e.Role != "" || e.Content != "" {
		t.Fatalf("meta = %+v", e)
	}
	if e := byKey["c2"]; e.Role != "system" || e.Start || !strings.Contains(e.Content, "we reviewed") {
		t.Fatalf("compaction summary = %+v", e)
	}
	// a subagent that writes more later is read from where it stopped
	writeLines(t, filepath.Join(dir, "s2", "subagents", "agent-x1.jsonl"), true, cAssistant("s3", 13, map[string]any{"type": "text", "text": "done"}))
	if got, _ := ReadClaude(path, &cur, Options{}); keys(got) != "s3" {
		t.Fatalf("subagent growth = %s", keys(got))
	}
}

func TestTruncateLargeToolOutput(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s3.jsonl")
	big := strings.Repeat("word ", 1000)
	writeLines(t, path, false, cUser("u1", 0, "go"), cToolResult("r1", 1, big))
	var cur Cursor
	got, err := ReadClaude(path, &cur, Options{MaxToolOutput: 100})
	if err != nil {
		t.Fatal(err)
	}
	c := got[1].Content
	if len(c) > 200 || !strings.Contains(c, "[truncated: ") || !strings.Contains(c, "of 5000 bytes kept]") {
		t.Fatalf("truncated = %q", c)
	}
	// cut at whitespace: the kept text ends with a whole word
	head := strings.TrimPrefix(c[:strings.Index(c, "\n[truncated")], "Tool result: ")
	if !strings.HasSuffix(head, "word") {
		t.Fatalf("head = %q", head)
	}
}

func codexLine(ordinal int, sec int, typ string, payload map[string]any) map[string]any {
	r := map[string]any{"timestamp": at(sec), "type": typ, "payload": payload}
	if ordinal > 0 {
		r["ordinal"] = ordinal
	}
	return r
}

// codexTurn writes one turn; start 0 writes lines without ordinals.
func codexTurn(start, sec int, prompt string) []any {
	n := func(i int) int {
		if start == 0 {
			return 0
		}
		return start + i
	}
	return []any{
		codexLine(n(0), sec, "event_msg", map[string]any{"type": "task_started"}),
		codexLine(n(1), sec, "event_msg", map[string]any{"type": "user_message", "message": prompt}),
		codexLine(n(2), sec, "response_item", map[string]any{"type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": prompt}}}),
		codexLine(n(3), sec+1, "response_item", map[string]any{"type": "reasoning", "summary": []map[string]any{{"type": "summary_text", "text": "check tests"}}, "encrypted_content": "zzz"}),
		codexLine(n(4), sec+1, "response_item", map[string]any{"type": "function_call", "name": "exec_command", "arguments": `{"cmd":"go test"}`}),
		codexLine(n(5), sec+2, "response_item", map[string]any{"type": "function_call_output", "output": "ok"}),
		codexLine(n(6), sec+3, "response_item", map[string]any{"type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": "Tests pass."}}}),
		codexLine(n(7), sec+3, "event_msg", map[string]any{"type": "agent_message", "message": "Tests pass."}),
		codexLine(n(8), sec+3, "event_msg", map[string]any{"type": "task_complete"}),
	}
}

func TestReadCodexByOrdinalAndCompressed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout-2026-12-10T14-00-00-th1.jsonl")
	writeLines(t, path, false, append([]any{codexLine(1, 0, "session_meta", map[string]any{"id": "th1"})}, codexTurn(2, 0, "run the tests")...)...)
	var cur Cursor
	got, err := ReadCodex(path, &cur, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var content []string
	for _, e := range got {
		if e.Content != "" {
			content = append(content, e.Role+"|"+e.Content)
		}
	}
	want := []string{"user|run the tests", "assistant|Thinking: check tests", `assistant|Tool call exec_command: {"cmd":"go test"}`, "tool|Tool result: ok", "assistant|Tests pass."}
	if strings.Join(content, "\n") != strings.Join(want, "\n") {
		t.Fatalf("content = %q", content)
	}
	if !got[2].Start || got[2].Key != "3" || !got[len(got)-1].End || cur.Ordinal != 10 {
		t.Fatalf("flags = %+v ... %+v, ordinal %d", got[2], got[len(got)-1], cur.Ordinal)
	}

	writeLines(t, path, true, codexTurn(11, 10, "again")...)
	// Codex compresses the cold rollout and removes the plain file
	data, _ := os.ReadFile(path)
	enc, _ := zstd.NewWriter(nil)
	if err := os.WriteFile(path+".zst", enc.EncodeAll(data, nil), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Remove(path)
	got, err = ReadCodex(path, &cur, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 9 || got[0].Key != "11" || got[1].Content != "again" {
		t.Fatalf("after compression = %s", keys(got))
	}
}

func TestReadCodexWithoutOrdinals(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout-old.jsonl")
	writeLines(t, path, false, codexTurn(0, 0, "old format")...)
	var cur Cursor
	got, _ := ReadCodex(path, &cur, Options{})
	if len(got) != 9 || got[0].Key != "1" || got[8].Key != "9" {
		t.Fatalf("keys = %s", keys(got))
	}
	writeLines(t, path, true, codexTurn(0, 5, "more")...)
	got, _ = ReadCodex(path, &cur, Options{})
	if len(got) != 9 || got[0].Key != "10" {
		t.Fatalf("keys = %s", keys(got))
	}
}

func TestScanFileHintNeedsTheKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.jsonl")
	var recs []any
	for i := 0; i < 5; i++ {
		recs = append(recs, cUser(fmt.Sprintf("k%d", i), i, "p"))
	}
	writeLines(t, path, false, recs...)
	var cur Cursor
	if got, _ := ReadClaude(path, &cur, Options{}); len(got) != 5 {
		t.Fatalf("first = %d", len(got))
	}
	fc := *cur.Files[path]
	// same size, other content: the hint does not match, so the file is
	// read again from the start and only unseen keys come back
	recs[4] = cUser("k9", 4, "p")
	writeLines(t, path, false, recs...)
	got, _ := ReadClaude(path, &cur, Options{})
	if keys(got) != "k9" {
		t.Fatalf("after rewrite = %s (hint was %+v)", keys(got), fc)
	}
}

func TestSegments(t *testing.T) {
	e := func(key string, start, end bool, content string) Entry {
		return Entry{Key: key, Start: start, End: end, Content: content}
	}
	got := Segments([]Entry{
		e("a", false, false, "late reply of the open turn"),
		e("b", false, true, ""),
		e("c", true, false, "prompt 1"),
		e("d", false, false, "answer 1"),
		e("f", true, false, "prompt 2"),
		e("g", false, false, "working"),
	})
	if len(got) != 3 {
		t.Fatalf("segments = %+v", got)
	}
	if !got[0].Continues || !got[0].Closed || keys(got[0].Entries) != "a" {
		t.Fatalf("first = %+v", got[0])
	}
	if got[1].Continues || !got[1].Closed || keys(got[1].Entries) != "c,d" {
		t.Fatalf("second = %+v", got[1])
	}
	if got[2].Closed || keys(got[2].Entries) != "f,g" {
		t.Fatalf("third = %+v", got[2])
	}
	// an end record alone closes the open turn
	if got := Segments([]Entry{e("x", false, true, "")}); len(got) != 1 || !got[0].Closed || !got[0].Continues {
		t.Fatalf("end only = %+v", got)
	}
	if got := Segments([]Entry{e("y", false, false, "")}); len(got) != 0 {
		t.Fatalf("bookkeeping only = %+v", got)
	}
}
