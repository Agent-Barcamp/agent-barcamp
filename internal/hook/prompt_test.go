package hook

import (
	"context"
	"encoding/json"
	"errors"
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

// A name set with /rename that is longer than a subtitle may be is shortened
// for others; the person is told so once, not the agent.
func TestPromptHookTellsOfATooLongName(t *testing.T) {
	paths := startHelper(t, fake.New(t))
	if err := os.WriteFile(filepath.Join(paths.Config, "config.json"), []byte(`{"attributes": [
		{"name": "working_on", "source": {"type": "working_on"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(t.TempDir(), "c.jsonl")
	name := "checkout service fails to export OpenTelemetry traces"
	lines := `{"type":"user","uuid":"u1","timestamp":"2026-12-10T14:00:00Z","message":{"role":"user","content":"look"}}` + "\n" +
		`{"type":"custom-title","customTitle":"` + name + `","sessionId":"r-1"}` + "\n"
	if err := os.WriteFile(transcript, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, paths, "claude-code", "SessionStart", map[string]string{"session_id": "r-1", "transcript_path": transcript}, nil)
	run(t, paths, "claude-code", "PreCompact", map[string]string{"session_id": "r-1", "transcript_path": transcript}, nil)
	// the name is known once the transcript was captured; until then only
	// the agent is reminded
	var got struct{ SystemMessage string }
	deadline := time.Now().Add(10 * time.Second)
	for got.SystemMessage == "" && time.Now().Before(deadline) {
		if out := run(t, paths, "claude-code", "UserPromptSubmit", map[string]string{"session_id": "r-1"}, nil); out != "" {
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatalf("prompt hook output %q (%v)", out, err)
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, want := range []string{"53 characters", "at most 40", `"checkout service fails to export"`, "/rename"} {
		if !strings.Contains(got.SystemMessage, want) {
			t.Errorf("notice %q lacks %q", got.SystemMessage, want)
		}
	}
	if again := run(t, paths, "claude-code", "UserPromptSubmit", map[string]string{"session_id": "r-1"}, nil); again != "" {
		t.Errorf("told twice: %q", again)
	}
	var st api.Status
	if err := agent.Dial(paths.Socket).Do(context.Background(), "GET", "/v1/status?harness_session_id=r-1", nil, &st); err != nil {
		t.Fatal(err)
	}
	if st.SubtitleLimit != api.MaxWorkingOn {
		t.Errorf("subtitle limit %d", st.SubtitleLimit)
	}
}

// Text the agent sets that is too long is refused; what was set stays.
func TestTooLongWorkingOnKeepsThePreviousOne(t *testing.T) {
	paths := startHelper(t, fake.New(t))
	if err := os.WriteFile(filepath.Join(paths.Config, "config.json"), []byte(`{"attributes": [
		{"name": "working_on", "source": {"type": "working_on"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, paths, "codex", "SessionStart", map[string]string{"session_id": "w-1"}, nil)
	local := agent.Dial(paths.Socket)
	set := func(text string) error {
		return local.Do(context.Background(), "POST", "/v1/sessions/w-1/working-on", api.HelperWorkingOnRequest{Text: text}, nil)
	}
	if err := set("Parser rewrite"); err != nil {
		t.Fatal(err)
	}
	var le *agent.LocalError
	if err := set(strings.Repeat("x", 41)); !errors.As(err, &le) || le.Status != 400 {
		t.Fatalf("too long: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var hs api.HelperSession
		if err := local.Do(context.Background(), "GET", "/v1/sessions/resolve?harness_session_id=w-1", nil, &hs); err != nil {
			t.Fatal(err)
		}
		if api.AttributeValue(hs.Attributes, "working_on") == "Parser rewrite" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("attributes %v", hs.Attributes)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
