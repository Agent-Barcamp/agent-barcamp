package capture

import (
	"path/filepath"
	"slices"
	"testing"
)

// touched collects the working directories and touched paths of entries.
func touched(entries []Entry) (cwds, paths []string) {
	for _, e := range entries {
		if e.Cwd != "" && !slices.Contains(cwds, e.Cwd) {
			cwds = append(cwds, e.Cwd)
		}
		paths = append(paths, e.Touched...)
	}
	return cwds, paths
}

func TestReadClaudeWorkingDirectoriesAndTouchedPaths(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	in := func(cwd string, r map[string]any) map[string]any {
		r["cwd"] = cwd
		return r
	}
	writeLines(t, path, false,
		in("/w/api", cUser("u1", 0, "compare with the vault")),
		in("/w/api", cAssistant("a1", 1,
			map[string]any{"type": "tool_use", "name": "Read", "input": map[string]any{"file_path": "/w/vault/config.yaml"}},
			map[string]any{"type": "tool_use", "name": "Edit", "input": map[string]any{"file_path": "/w/api/main.go"}},
			map[string]any{"type": "tool_use", "name": "Grep", "input": map[string]any{"pattern": "x", "path": "/w/lib"}},
			map[string]any{"type": "tool_use", "name": "Glob", "input": map[string]any{"pattern": "*.go", "path": "docs"}},
			map[string]any{"type": "tool_use", "name": "Bash", "input": map[string]any{"command": "cd /w/tools && make; git -C ../other status"}},
			map[string]any{"type": "tool_use", "name": "WebFetch", "input": map[string]any{"url": "https://example.com/a/b"}},
		)),
		in("/w/tools", cToolResult("r1", 2, "ok")),
	)
	var cur Cursor
	got, err := ReadClaude(path, &cur, Options{})
	if err != nil {
		t.Fatal(err)
	}
	cwds, paths := touched(got)
	if !slices.Equal(cwds, []string{"/w/api", "/w/tools"}) {
		t.Errorf("working directories %v", cwds)
	}
	want := []string{"/w/vault/config.yaml", "/w/api/main.go", "/w/lib", "/w/api/docs", "/w/tools", "/w/other"}
	if !slices.Equal(paths, want) {
		t.Errorf("touched %v, want %v", paths, want)
	}
}

func TestReadCodexWorkingDirectoriesAndTouchedPaths(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout-2026-12-10T14-00-00-th3.jsonl")
	patch := "*** Begin Patch\n*** Update File: app/login.go\n*** End Patch\n"
	writeLines(t, path, false,
		codexLine(1, 0, "turn_context", map[string]any{"cwd": "/w/api", "model": "m"}),
		codexLine(2, 0, "event_msg", map[string]any{"type": "user_message", "message": "fix it"}),
		codexLine(3, 1, "response_item", map[string]any{"type": "custom_tool_call", "name": "apply_patch", "input": patch}),
		codexLine(4, 2, "response_item", map[string]any{"type": "function_call", "name": "exec_command", "arguments": `{"cmd":"make","workdir":"/w/vault"}`}),
		codexLine(5, 3, "response_item", map[string]any{"type": "custom_tool_call", "name": "exec",
			"input": `text((await tools.exec_command({cmd:"cd /w/lib && go test", workdir: "/w/tools"})).output)`}),
		codexLine(6, 4, "response_item", map[string]any{"type": "local_shell_call", "action": map[string]any{"command": []string{"ls"}, "working_directory": "/w/docs"}}),
		codexLine(7, 5, "event_msg", map[string]any{"type": "task_complete"}),
	)
	var cur Cursor
	got, err := ReadCodex(path, &cur, Options{})
	if err != nil {
		t.Fatal(err)
	}
	cwds, paths := touched(got)
	if !slices.Equal(cwds, []string{"/w/api"}) {
		t.Errorf("working directories %v", cwds)
	}
	want := []string{"/w/api/app/login.go", "/w/vault", "/w/tools", "/w/lib", "/w/docs"}
	if !slices.Equal(paths, want) {
		t.Errorf("touched %v, want %v", paths, want)
	}
	// The working directory carries over to the next read.
	writeLines(t, path, true, codexLine(8, 6, "event_msg", map[string]any{"type": "user_message", "message": "again"}))
	got, err = ReadCodex(path, &cur, Options{})
	if err != nil || len(got) != 1 || got[0].Cwd != "/w/api" {
		t.Fatalf("next read %+v %v", got, err)
	}
}

func TestSegmentsKeepWorkingDirectoriesOfBookkeeping(t *testing.T) {
	segs := Segments([]Entry{
		{Key: "2", Role: "user", Content: "go", Start: true, Cwd: "/w/api"},
		{Key: "3", Cwd: "/w/vault", Touched: []string{"/w/lib/x"}},
		{Key: "4", Role: "assistant", Content: "done", End: true, Cwd: "/w/vault"},
	})
	if len(segs) != 1 {
		t.Fatalf("segments %+v", segs)
	}
	if s := segs[0]; !slices.Equal(s.Cwds, []string{"/w/api", "/w/vault"}) || !slices.Equal(s.Touched, []string{"/w/lib/x"}) {
		t.Fatalf("segment %+v", s)
	}
}
