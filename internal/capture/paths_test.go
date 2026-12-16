package capture

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestReadClaudeEditedPathsAndTitle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	writeLines(t, path, false,
		cUser("u1", 0, "fix the login"),
		map[string]any{"type": "ai-title", "aiTitle": "Neutral title one", "sessionId": "s"},
		cAssistant("a1", 1,
			map[string]any{"type": "tool_use", "name": "Edit", "input": map[string]any{"file_path": "/w/app/login.go", "old_string": "a", "new_string": "b"}},
			map[string]any{"type": "tool_use", "name": "Read", "input": map[string]any{"file_path": "/w/app/read.go"}},
			map[string]any{"type": "tool_use", "name": "Write", "input": map[string]any{"file_path": "/w/app/new.go", "content": "x"}},
			map[string]any{"type": "tool_use", "name": "NotebookEdit", "input": map[string]any{"notebook_path": "/w/app/n.ipynb"}},
		),
	)
	var cur Cursor
	got, err := ReadClaude(path, &cur, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, e := range got {
		paths = append(paths, e.Paths...)
	}
	if !slices.Equal(paths, []string{"/w/app/login.go", "/w/app/new.go", "/w/app/n.ipynb"}) {
		t.Fatalf("paths %v", paths)
	}
	if got := cur.Title; got != "Neutral title one" {
		t.Fatalf("title %q", got)
	}
	read := func(records ...any) Cursor {
		t.Helper()
		writeLines(t, path, true, records...)
		if _, err := ReadClaude(path, &cur, Options{}); err != nil {
			t.Fatal(err)
		}
		return cur
	}
	// The latest generated title wins.
	if got := read(map[string]any{"type": "ai-title", "aiTitle": "Neutral title two", "sessionId": "s"}).Title; got != "Neutral title two" {
		t.Fatalf("later ai-title %q", got)
	}
	// A title the person chose is kept apart from generated ones, also later ones.
	if got := read(map[string]any{"type": "custom-title", "customTitle": "Chosen title", "sessionId": "s"}); got.CustomTitle != "Chosen title" {
		t.Fatalf("custom title %+v", got)
	}
	if got := read(map[string]any{"type": "ai-title", "aiTitle": "Neutral title three", "sessionId": "s"}); got.CustomTitle != "Chosen title" || got.Title != "Neutral title three" {
		t.Fatalf("ai-title after a custom title %+v", got)
	}
	if c := cur.Clone(); c.CustomTitle != "Chosen title" || c.Title != "Neutral title three" {
		t.Fatalf("copied titles %+v", c)
	}
	// A subagent's file never sets the session's title.
	writeLines(t, filepath.Join(dir, "s", "subagents", "agent-x.jsonl"), false,
		map[string]any{"type": "custom-title", "customTitle": "Subagent title", "sessionId": "x"})
	if got := read(); got.CustomTitle != "Chosen title" {
		t.Fatalf("subagent title %+v", got)
	}
}

func TestReadClaudeOlderSummaryTitle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	writeLines(t, path, false, map[string]any{"type": "summary", "summary": "Neutral summary", "leafUuid": "u1"})
	var cur Cursor
	if _, err := ReadClaude(path, &cur, Options{}); err != nil || cur.Title != "Neutral summary" {
		t.Fatalf("summary title %q %v", cur.Title, err)
	}
}

func TestReadCodexEditedPaths(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout-2026-12-10T14-00-00-th2.jsonl")
	patch := "*** Begin Patch\n*** Update File: app/login.go\n@@\n-a\n+b\n*** Add File: app/new.go\n+x\n*** Delete File: app/old.go\n*** End Patch\n"
	writeLines(t, path, false,
		codexLine(1, 0, "event_msg", map[string]any{"type": "user_message", "message": "fix it"}),
		codexLine(2, 1, "response_item", map[string]any{"type": "custom_tool_call", "name": "apply_patch", "input": patch}),
		codexLine(3, 2, "response_item", map[string]any{"type": "function_call", "name": "apply_patch", "arguments": `{"input":"*** Begin Patch\n*** Update File: app/other.go\n*** End Patch"}`}),
		codexLine(4, 3, "response_item", map[string]any{"type": "function_call", "name": "exec_command", "arguments": `{"cmd":"*** Update File: not/a/patch.go"}`}),
	)
	var cur Cursor
	got, err := ReadCodex(path, &cur, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, e := range got {
		paths = append(paths, e.Paths...)
	}
	if !slices.Equal(paths, []string{"app/login.go", "app/new.go", "app/old.go", "app/other.go"}) {
		t.Fatalf("paths %v", paths)
	}
}
