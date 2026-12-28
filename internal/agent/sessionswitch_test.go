package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
)

// The harness session ids of a Claude Code process before and after
// /resume or /clear; a transcript is named after its session.
const (
	idA = "11111111-1111-4111-8111-111111111111"
	idB = "22222222-2222-4222-8222-222222222222"
)

func (h *testHelper) transcript(hsid string) string {
	return filepath.Join(h.dir, hsid+".jsonl")
}

// claudeSays writes the registry entry of pid, which names the session the
// process runs.
func claudeSays(t *testing.T, h *testHelper, pid int, hsid string) {
	t.Helper()
	dir := filepath.Join(h.dir, "claude", "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	entry, _ := json.Marshal(map[string]any{"pid": pid, "sessionId": hsid})
	if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(pid)+".json"), entry, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (h *testHelper) known(hsid string) bool {
	_, ok := h.agent.serverIDOf(hsid)
	return ok
}

func (h *testHelper) end(t *testing.T, hsid string) {
	t.Helper()
	if err := h.local.Do(context.Background(), "POST", "/v1/sessions/"+hsid+"/end", nil, nil); err != nil {
		t.Fatal(err)
	}
}

func ended(t *testing.T, srv *fake.Server, id string) {
	t.Helper()
	eventually(t, "the server session "+id+" ended", func() bool {
		s, _ := srv.Session(id)
		return s.State == api.StateEnded
	})
}

// fromMod registers as the Claude Code mod does, which is not a hook, and
// returns the status.
func (h *testHelper) fromMod(t *testing.T, req api.HelperRegisterRequest) int {
	t.Helper()
	body, _ := json.Marshal(req)
	r, err := http.NewRequest("POST", "http://agent-barcamp/v1/sessions", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("User-Agent", "Bun/1.3")
	resp, err := h.local.http.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// refused registers from the mod and expects the helper to turn the session
// down.
func (h *testHelper) refused(t *testing.T, req api.HelperRegisterRequest) {
	t.Helper()
	if status := h.fromMod(t, req); status != 409 {
		t.Errorf("registering %s = %d, want 409", req.HarnessSessionID, status)
	}
	if h.known(req.HarnessSessionID) {
		t.Errorf("the helper keeps %s", req.HarnessSessionID)
	}
}

func claude(hsid, transcript string, pid int) api.HelperRegisterRequest {
	return api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: hsid, TranscriptPath: transcript, PID: pid}
}

func otherProcess(t *testing.T) int {
	t.Helper()
	proc := exec.Command("sleep", "60")
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proc.Process.Kill(); _ = proc.Wait() })
	return proc.Process.Pid
}

// A plugin that kept the id of the session before /resume registers it again
// with the transcript of the running one.
func TestRegistrationWithAnotherSessionsTranscriptRefused(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	h.register(t, claude(idB, h.transcript(idB), os.Getpid()))
	h.refused(t, claude(idA, h.transcript(idB), 0))
	if n := len(srv.Sessions()); n != 1 {
		t.Fatalf("%d server sessions, want 1", n)
	}
}

func TestLateRegistrationOfAnEndedSession(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	pid := os.Getpid()
	first := h.register(t, claude(idA, h.transcript(idA), pid))
	h.end(t, idA)
	ended(t, srv, first.Session.ID)
	// the registry may still name it
	claudeSays(t, h, pid, idA)
	h.refused(t, claude(idA, h.transcript(idA), 0))
	ended(t, srv, first.Session.ID)

	// a resume, by the SessionStart hook
	again := h.register(t, claude(idA, h.transcript(idA), pid))
	if again.Session.ID != first.Session.ID {
		t.Fatalf("resumed as %s, was %s", again.Session.ID, first.Session.ID)
	}
	if status := h.fromMod(t, claude(idA, h.transcript(idA), 0)); status != 200 {
		t.Fatalf("registering the resumed session again = %d", status)
	}
	if s, _ := srv.Session(first.Session.ID); s.State == api.StateEnded {
		t.Fatal("the resumed session is ended")
	}
}

// A Claude Code process runs one session at a time.
func TestClaudeProcessEndsItsPreviousSession(t *testing.T) {
	for _, tc := range []struct {
		name string
		pid  int // of the second registration; 0 is found in the registry
	}{{"pid from the hook", os.Getpid()}, {"pid from the registry", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			srv := fake.New(t)
			h := startHelper(t, srv, nil)
			a := h.register(t, claude(idA, h.transcript(idA), os.Getpid()))
			claudeSays(t, h, os.Getpid(), idB)
			b := h.register(t, claude(idB, h.transcript(idB), tc.pid))
			if h.known(idA) {
				t.Fatal("the previous session is still there")
			}
			ended(t, srv, a.Session.ID)
			if s, _ := srv.Session(b.Session.ID); s.State == api.StateEnded {
				t.Fatal("the running session is ended")
			}
		})
	}
}

// Nested and test sessions run in processes of their own, or in none the
// helper knows; Codex's app-server runs several sessions in one process.
func TestSessionsThatDoNotEndEachOther(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	pid := os.Getpid()
	h.register(t, claude("parent", "", pid))
	h.register(t, claude("nested", "", otherProcess(t)))
	h.register(t, claude("unknown-process", "", 0))
	h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "x", PID: pid})
	h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "y", PID: pid})
	for _, id := range []string{"parent", "nested", "unknown-process", "x", "y"} {
		if !h.known(id) {
			t.Errorf("%s ended", id)
		}
	}
}

// pidOf is the process the helper knows for a session; 0 for none.
func (h *testHelper) pidOf(hsid string) int {
	h.agent.mu.Lock()
	defer h.agent.mu.Unlock()
	if s, ok := h.agent.st.Sessions[hsid]; ok {
		return s.PID
	}
	return 0
}

// quiet ages a session's last hook past the registry's lag.
func (h *testHelper) quiet(hsid string) {
	h.agent.mu.Lock()
	defer h.agent.mu.Unlock()
	h.agent.st.Sessions[hsid].LastHook = time.Now().Add(-time.Minute)
}

// beats waits for heartbeats that started after the call.
func beats(t *testing.T, srv *fake.Server, id string) {
	t.Helper()
	n := srv.Updates(id)
	eventually(t, "heartbeats", func() bool { return srv.Updates(id) >= n+3 })
}

// /resume as Claude Code 2.1.358 does it: the SessionStart hook runs while
// the registry still names the session before, so it finds no pid.
func TestResumeWhileTheRegistryNamesTheSessionBefore(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, func(c *Config) { c.HeartbeatInterval = 30 * time.Millisecond })
	proc := exec.Command("sleep", "60")
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proc.Process.Kill(); _ = proc.Wait() })
	pid := proc.Process.Pid
	inbox := newFakeInbox(t, h.dir, h.transcript(idA))
	// A, /clear to B, /resume A
	claudeSays(t, h, pid, idA)
	first := h.register(t, claude(idA, h.transcript(idA), pid))
	h.end(t, idA)
	claudeSays(t, h, pid, idB)
	h.register(t, claude(idB, h.transcript(idB), pid))
	h.end(t, idB)
	again := h.register(t, claude(idA, h.transcript(idA), 0))
	if again.Session.ID != first.Session.ID {
		t.Fatalf("resumed as %s, was %s", again.Session.ID, first.Session.ID)
	}
	beats(t, srv, first.Session.ID)

	entry, _ := json.Marshal(map[string]any{"pid": pid, "sessionId": idA, "messagingSocketPath": inbox.path, "peerProtocol": 1})
	if err := os.WriteFile(filepath.Join(h.dir, "claude", "sessions", strconv.Itoa(pid)+".json"), entry, 0o600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the pid", func() bool { return h.pidOf(idA) == pid })
	msg := srv.Post(api.Principal{Person: "bob", DisplayName: "Bob"}, api.PostMessageRequest{
		ToSessionID: first.Session.ID, Kind: api.KindQuestion, Body: "there?",
	})
	eventually(t, "the message in the inbox", func() bool { return inbox.count(msg.ID) == 1 })

	_ = proc.Process.Kill()
	_ = proc.Wait()
	ended(t, srv, first.Session.ID)
}

// The pid learned later ends what the process ran before, if it is still
// there, and nothing that was heard from since.
func TestPIDLearnedLaterEndsThePreviousSession(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, func(c *Config) { c.HeartbeatInterval = 30 * time.Millisecond })
	pid := os.Getpid()
	claudeSays(t, h, pid, idB)
	b := h.register(t, claude(idB, h.transcript(idB), pid))
	a := h.register(t, claude(idA, h.transcript(idA), 0))
	beats(t, srv, a.Session.ID)
	if !h.known(idB) {
		t.Fatal("the session the registry names ended")
	}
	claudeSays(t, h, pid, idA)
	ended(t, srv, b.Session.ID)
	if h.pidOf(idA) != pid {
		t.Fatalf("pid = %d", h.pidOf(idA))
	}
}

// The registry tells a switch whose hooks did not reach the helper.
func TestHeartbeatEndsSessionItsProcessLeft(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, func(c *Config) { c.HeartbeatInterval = 30 * time.Millisecond })
	claudeSays(t, h, os.Getpid(), idA)
	a := h.register(t, claude(idA, h.transcript(idA), os.Getpid()))
	// the registry lags behind a hook by a moment
	claudeSays(t, h, os.Getpid(), idB)
	beats(t, srv, a.Session.ID)
	if !h.known(idA) {
		t.Fatal("a session just heard from ended")
	}
	h.quiet(idA)
	ended(t, srv, a.Session.ID)
}

// A ghost an earlier helper saved: a session without a process whose
// transcript is another session's. It ends at once, and nothing of that
// transcript is uploaded under it.
func TestSavedGhostEndsWithoutUploadingTheTranscript(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	ghost := h.register(t, claude(idA, "", 0))
	live := h.register(t, claude(idB, h.transcript(idB), os.Getpid()))
	h.stop()
	for _, m := range []map[string]any{
		{"type": "user", "uuid": "u1", "timestamp": "2026-12-10T14:00:00Z", "message": map[string]any{"role": "user", "content": "the running session's prompt"}},
		{"type": "assistant", "uuid": "u2", "timestamp": "2026-12-10T14:00:01Z", "message": map[string]any{"role": "assistant", "content": "answer"}},
		{"type": "system", "subtype": "turn_duration", "uuid": "u3", "timestamp": "2026-12-10T14:00:02Z"},
	} {
		appendLine(h.transcript(idB), m)
	}
	// what the earlier helper wrote
	path := filepath.Join(h.paths.State, "state.json")
	var st state
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &st)
	}
	if err != nil {
		t.Fatal(err)
	}
	st.Sessions[idA].TranscriptPath = h.transcript(idB)
	data, _ = json.Marshal(st)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	path = memFile(filepath.Join(h.paths.State, "memory"), idA)
	var ms memSession
	data, err = os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &ms)
	}
	if err != nil {
		t.Fatal(err)
	}
	ms.Transcript = h.transcript(idB)
	data, _ = json.Marshal(ms)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	h2 := startHelperAt(t, srv, h.paths, func(c *Config) {
		c.HeartbeatInterval = 200 * time.Millisecond
		c.HoldWindow = 10 * time.Millisecond
	})
	ended(t, srv, ghost.Session.ID)
	eventually(t, "the running session's turn", func() bool { return len(srv.Turns(live.Session.ID)) > 0 })
	if h2.known(idA) || !h2.known(idB) {
		t.Errorf("known: ghost %v, running %v", h2.known(idA), h2.known(idB))
	}
	// give a wrong upload the time it would take
	time.Sleep(200 * time.Millisecond)
	for _, turn := range srv.Turns(ghost.Session.ID) {
		for _, e := range turn.Entries {
			if strings.Contains(e.Content, "running session") {
				t.Fatalf("uploaded under the ghost: %q", e.Content)
			}
		}
	}
}

// A Claude Code process's MCP server asks by its environment's inbox socket
// and its ancestors: it must get the session the process runs now, or none.
func TestResolveAfterASwitch(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	pid, parent := os.Getpid(), os.Getppid()
	resolve := func() string {
		t.Helper()
		var hs api.HelperSession
		err := h.local.Do(context.Background(), "GET", "/v1/sessions/resolve?inbox_socket=/x/inbox.sock&pids="+
			strconv.Itoa(pid)+","+strconv.Itoa(parent), nil, &hs)
		var le *LocalError
		if errors.As(err, &le) && le.Status == 404 {
			return ""
		}
		if err != nil {
			t.Fatal(err)
		}
		return hs.HarnessSessionID
	}
	// a session that started this one runs in an ancestor
	h.register(t, claude("outer", "", parent))
	claudeSays(t, h, pid, idA)
	req := claude(idA, h.transcript(idA), pid)
	req.InboxSocket = "/x/inbox.sock"
	h.register(t, req)
	if got := resolve(); got != idA {
		t.Fatalf("before the switch: %q", got)
	}
	// the registry names the new session, the old one has not ended
	claudeSays(t, h, pid, idB)
	if got := resolve(); got != "" {
		t.Fatalf("after the switch, before any hook: %q", got)
	}
	h.end(t, idA)
	if got := resolve(); got != "" {
		t.Fatalf("after the old session ended: %q", got)
	}
	h.register(t, claude(idB, h.transcript(idB), 0))
	if got := resolve(); got != idB {
		t.Fatalf("after the new session registered: %q", got)
	}
	// a Codex session that Claude Code started is nearer than Claude Code
	h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "codex", PID: pid})
	if got := resolve(); got != "codex" {
		t.Fatalf("codex: %q", got)
	}
}
