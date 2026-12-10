package hook

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
)

func gitInit(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	cmd := exec.Command("git", "init", "-q", dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	return dir
}

func TestPrepareCommitMsgAddsTrailer(t *testing.T) {
	srv := fake.New(t)
	paths := startHelper(t, srv)
	repo := gitInit(t)
	sub := filepath.Join(repo, "internal")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	local := agent.Dial(paths.Socket)
	ctx := context.Background()
	var other, mine api.RegisterSessionResponse
	if err := local.Do(ctx, "POST", "/v1/sessions", api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "elsewhere", Cwd: t.TempDir()}, &other); err != nil {
		t.Fatal(err)
	}
	if err := local.Do(ctx, "POST", "/v1/sessions", api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "here", Cwd: sub}, &mine); err != nil {
		t.Fatal(err)
	}
	msg := filepath.Join(repo, ".git", "COMMIT_EDITMSG")
	if err := os.WriteFile(msg, []byte("fix: login\n\nLonger text.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := PrepareCommitMsg(ctx, paths, repo, msg, "message"); err != nil {
		t.Fatal(err)
	}
	// amending in the same session does not repeat it
	if err := PrepareCommitMsg(ctx, paths, repo, msg, "commit"); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(msg)
	want := "fix: login\n\nLonger text.\n\nAgent-Session: " + mine.Session.ID + "\n"
	if string(data) != want {
		t.Fatalf("message = %q, want %q", data, want)
	}

	// another repository without a session stays untouched
	plain := gitInit(t)
	msg2 := filepath.Join(plain, ".git", "COMMIT_EDITMSG")
	_ = os.WriteFile(msg2, []byte("chore: x\n"), 0o600)
	if err := PrepareCommitMsg(ctx, paths, plain, msg2, ""); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(msg2); string(data) != "chore: x\n" {
		t.Fatalf("untouched message = %q", data)
	}
	// without a helper nothing happens either
	if err := PrepareCommitMsg(ctx, agent.Paths{Socket: filepath.Join(t.TempDir(), "none.sock")}, repo, msg2, ""); err != nil {
		t.Fatal(err)
	}
}

func TestInstallGitHookChainsExistingHook(t *testing.T) {
	repo := gitInit(t)
	hooks := filepath.Join(repo, ".git", "hooks")
	existing := "#!/bin/sh\necho mine >> \"$1\"\n"
	if err := os.WriteFile(filepath.Join(hooks, "prepare-commit-msg"), []byte(existing), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	path, err := InstallGitHook(ctx, repo, "/opt/agent-barcamp")
	if err != nil {
		t.Fatal(err)
	}
	// installing again replaces only our hook
	if _, err := InstallGitHook(ctx, filepath.Join(repo), "/opt/agent-barcamp-2"); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), hookMarker) || !strings.Contains(string(data), "'/opt/agent-barcamp-2'") {
		t.Fatalf("hook = %s", data)
	}
	if chained, _ := os.ReadFile(filepath.Join(hooks, chainedName)); string(chained) != existing {
		t.Fatalf("chained hook = %q", chained)
	}
	// the hook runs the chained one and survives a missing binary
	msg := filepath.Join(t.TempDir(), "msg")
	_ = os.WriteFile(msg, []byte("subject\n"), 0o600)
	cmd := exec.Command(path, msg, "message")
	cmd.Env = append(os.Environ(), "PATH=/usr/bin:/bin")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("hook failed: %v: %s", err, out)
	}
	if data, _ := os.ReadFile(msg); string(data) != "subject\nmine\n" {
		t.Fatalf("message = %q", data)
	}
}

func TestPreCompactCheckpoints(t *testing.T) {
	srv := fake.New(t)
	paths := startHelper(t, srv)
	transcript := filepath.Join(t.TempDir(), "c.jsonl")
	line := `{"type":"user","uuid":"u1","timestamp":"2026-12-10T14:00:00Z","message":{"role":"user","content":"compact soon"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, paths, "claude-code", "SessionStart", map[string]string{"session_id": "pc-1", "transcript_path": transcript}, nil)
	run(t, paths, "claude-code", "UserPromptSubmit", map[string]string{"session_id": "pc-1"}, nil)
	run(t, paths, "claude-code", "PreCompact", map[string]string{"session_id": "pc-1", "transcript_path": transcript}, nil)
	local := agent.Dial(paths.Socket)
	deadline := time.Now().Add(10 * time.Second)
	for {
		var turns []api.HelperTurn
		if err := local.Do(context.Background(), "GET", "/v1/turns/pc-1", nil, &turns); err == nil && len(turns) == 1 && turns[0].Preview == "compact soon" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("PreCompact queued no turn")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
