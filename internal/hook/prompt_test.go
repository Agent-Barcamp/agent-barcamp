package hook

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
)

// promptContext runs the prompt hook and returns the context it adds, ""
// for none.
func promptContext(t *testing.T, paths agent.Paths, harness, id string) string {
	t.Helper()
	out := run(t, paths, harness, "UserPromptSubmit", map[string]string{"session_id": id}, nil)
	if out == "" {
		return ""
	}
	var got struct {
		HookSpecificOutput struct{ HookEventName, AdditionalContext string }
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.HookSpecificOutput.HookEventName != "UserPromptSubmit" {
		t.Fatalf("prompt hook output %q (%v)", out, err)
	}
	return got.HookSpecificOutput.AdditionalContext
}

// The prompt hook reminds the agent once to say what the session works on,
// and again only when the branch moved on since it did.
func TestPromptHookRemindsOnceToSetWorkingOn(t *testing.T) {
	srv := fake.New(t)
	paths := startHelper(t, srv)
	if err := os.WriteFile(filepath.Join(paths.Config, "config.json"), []byte(`{"attributes": [
		{"name": "branch", "source": {"type": "git_branch"}},
		{"name": "working_on", "source": {"type": "working_on"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := gitInit(t)
	checkout := func(branch string) {
		if out, err := exec.Command("git", "-C", repo, "checkout", "-q", "-b", branch).CombinedOutput(); err != nil {
			t.Fatalf("checkout: %v: %s", err, out)
		}
	}
	checkout("feat/parser")
	harnesses := []string{"claude-code", "codex"}
	local := agent.Dial(paths.Socket)
	for _, harness := range harnesses {
		id := harness + "-n"
		run(t, paths, harness, "SessionStart", map[string]string{"session_id": id, "cwd": repo}, nil)
		if text := promptContext(t, paths, harness, id); !strings.Contains(text, "barcamp_working_on") {
			t.Fatalf("%s: no reminder for an unnamed session: %q", harness, text)
		}
		if text := promptContext(t, paths, harness, id); text != "" {
			t.Fatalf("%s: reminded twice: %q", harness, text)
		}
		var hs api.HelperSession
		if err := local.Do(context.Background(), "GET", "/v1/sessions/resolve?harness_session_id="+id, nil, &hs); err != nil || hs.State != api.StateBusy {
			t.Fatalf("%s: the prompt did not mark the session busy: %+v %v", harness, hs, err)
		}
		if err := local.Do(context.Background(), "POST", "/v1/sessions/"+id+"/working-on", api.HelperWorkingOnRequest{Text: "Parser rewrite"}, nil); err != nil {
			t.Fatal(err)
		}
		if text := promptContext(t, paths, harness, id); text != "" {
			t.Fatalf("%s: reminded after it was set: %q", harness, text)
		}
	}
	// a new branch reminds each session once
	checkout("feat/lexer")
	for _, harness := range harnesses {
		id := harness + "-n"
		if text := promptContext(t, paths, harness, id); !strings.Contains(text, "feat/lexer") || !strings.Contains(text, "barcamp_working_on") {
			t.Fatalf("%s: no reminder after the branch changed: %q", harness, text)
		}
		if text := promptContext(t, paths, harness, id); text != "" {
			t.Fatalf("%s: reminded of the branch twice: %q", harness, text)
		}
	}
	// an unknown session stays silent
	if text := promptContext(t, paths, "claude-code", "never"); text != "" {
		t.Fatalf("output for an unknown session: %q", text)
	}
}
