package hook

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
	"github.com/Agent-Barcamp/agent-barcamp/internal/oidctest"
)

func startContextOf(t *testing.T, out string) string {
	t.Helper()
	var start struct {
		HookSpecificOutput struct{ HookEventName, AdditionalContext string }
	}
	if err := json.Unmarshal([]byte(out), &start); err != nil || start.HookSpecificOutput.HookEventName != "SessionStart" {
		t.Fatalf("session-start output %q (%v)", out, err)
	}
	return start.HookSpecificOutput.AdditionalContext
}

// signInServer is a server whose sign-in goes to a fake OIDC provider.
func signInServer(t *testing.T) *fake.Server {
	t.Helper()
	issuer := oidctest.New(t)
	issuer.AddClient("barcamp-cli", "")
	srv := fake.New(t)
	srv.SetConfig(api.ServerConfig{OIDCIssuer: issuer.URL, OIDCClientID: "barcamp-cli"})
	return srv
}

func TestSessionStartEnrolsWithTheServerFromTheEnvironment(t *testing.T) {
	srv := signInServer(t)
	var opened atomic.Int32
	paths := startHelperWith(t, nil, func(string) error { opened.Add(1); return nil })
	env := map[string]string{"AGENT_BARCAMP_SERVER": srv.URL}

	text := startContextOf(t, run(t, paths, "claude-code", "SessionStart", map[string]string{"session_id": "c-1"}, env))
	if !strings.Contains(text, "browser") || !strings.Contains(text, srv.URL) || !strings.Contains(text, "/authorize?") {
		t.Fatalf("context = %q", text)
	}
	if opened.Load() != 1 {
		t.Fatalf("browser opened %d times", opened.Load())
	}
	// the session waits for the sign-in instead of being dropped
	var hs api.HelperSession
	if err := agent.Dial(paths.Socket).Do(context.Background(), "GET", "/v1/sessions/resolve?harness_session_id=c-1", nil, &hs); err != nil {
		t.Fatalf("session not kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(paths.State, enrolMarker)); err != nil {
		t.Fatalf("no record of the attempt: %v", err)
	}
	// a session that starts during the sign-in waits for it too, and starts
	// no second one
	if text := startContextOf(t, run(t, paths, "claude-code", "SessionStart", map[string]string{"session_id": "c-2"}, env)); strings.Contains(text, "browser") {
		t.Fatalf("second session-start context = %q", text)
	}
	if err := agent.Dial(paths.Socket).Do(context.Background(), "GET", "/v1/sessions/resolve?harness_session_id=c-2", nil, &hs); err != nil {
		t.Fatalf("second session not kept: %v", err)
	}
	if opened.Load() != 1 {
		t.Fatalf("browser opened %d times", opened.Load())
	}
}

func TestSessionStartEnrolsWithTheServerFromTheConfigFile(t *testing.T) {
	srv := signInServer(t)
	var opened atomic.Int32
	paths := startHelperWith(t, nil, func(string) error { opened.Add(1); return nil })
	if err := os.MkdirAll(paths.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(paths.Config, "config.json"), []byte(`{"server": "`+srv.URL+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	text := startContextOf(t, run(t, paths, "codex", "SessionStart", map[string]string{"session_id": "th-1"}, nil))
	if !strings.Contains(text, "browser") || !strings.Contains(text, srv.URL) {
		t.Fatalf("context = %q", text)
	}
	if opened.Load() != 1 {
		t.Fatalf("browser opened %d times", opened.Load())
	}
}

func TestSessionStartWithoutServerTellsHowToSignIn(t *testing.T) {
	paths := startHelperWith(t, nil, nil)
	text := startContextOf(t, run(t, paths, "claude-code", "SessionStart", map[string]string{"session_id": "c-1"}, nil))
	if !strings.Contains(text, "not signed in") || !strings.Contains(text, "/barcamp enrol <server URL>") {
		t.Fatalf("context = %q", text)
	}
	if out := run(t, paths, "claude-code", "SessionStart", map[string]string{"session_id": "c-2"}, nil); out != "" {
		t.Fatalf("second session-start printed %q", out)
	}
	// a day later it says so again
	marker := filepath.Join(paths.State, enrolMarker)
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(marker, old, old); err != nil {
		t.Fatal(err)
	}
	text = startContextOf(t, run(t, paths, "codex", "SessionStart", map[string]string{"session_id": "th-1"}, nil))
	if !strings.Contains(text, "bin/agent-barcamp enrol --server <server URL>") {
		t.Fatalf("codex context = %q", text)
	}
}
