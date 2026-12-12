package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeRegistryInbox(t *testing.T) {
	home := t.TempDir()
	pid := os.Getpid()
	p := strconv.Itoa(pid)
	// the shape Claude Code 2.1 writes; trailing bytes after the record are ignored
	writeFile(t, filepath.Join(home, "sessions", p+".json"),
		`{"pid":`+p+`,"sessionId":"s-1","cwd":"/w","procStart":"3999611","peerProtocol":1,"kind":"interactive","messagingSocketPath":"/run/cc/`+p+`.sock","status":"busy"}garbage`)
	writeFile(t, filepath.Join(home, "sessions", p+".old.key"), `{"peerToken":"stale","procStart":"1"}`)
	writeFile(t, filepath.Join(home, "sessions", p+".abc.key"), `{"peerToken":"fresh","procStart":"3999611"}`)

	d := &ClaudeDeliverer{Home: home}
	s := &Session{HarnessSessionID: "s-1", PID: pid, InboxSocket: "/from/hook.sock", InboxToken: "hook-token"}
	socket, token, err := d.inbox(s)
	if err != nil || socket != "/run/cc/"+p+".sock" || token != "fresh" {
		t.Fatalf("inbox = %q %q %v", socket, token, err)
	}
	if busy, known := d.Busy(s); !busy || !known {
		t.Fatalf("Busy = %v %v", busy, known)
	}
	if got := ClaudeSessionPID(home, "s-1", []int{1, pid}); got != pid {
		t.Fatalf("ClaudeSessionPID = %d", got)
	}
	if got := ClaudeSessionPID(home, "other", []int{pid}); got != 0 {
		t.Fatalf("ClaudeSessionPID for another session = %d", got)
	}

	// another session's id: fall back to what the hook passed
	s2 := &Session{HarnessSessionID: "s-2", InboxSocket: "/from/hook.sock", InboxToken: "hook-token"}
	if socket, token, err := d.inbox(s2); err != nil || socket != "/from/hook.sock" || token != "hook-token" {
		t.Fatalf("fallback inbox = %q %q %v", socket, token, err)
	}
	if _, _, err := d.inbox(&Session{HarnessSessionID: "s-3"}); err != errNoInbox {
		t.Fatalf("no inbox = %v", err)
	}
	// a stored socket that the registry names for another session is that
	// session's inbox (a state kept from an older helper): never written to
	leaked := &Session{HarnessSessionID: "s-4", InboxSocket: "/run/cc/" + p + ".sock", InboxToken: "hook-token"}
	if socket, _, err := d.inbox(leaked); err != errNoInbox {
		t.Fatalf("another session's inbox = %q %v", socket, err)
	}
	if got := ClaudeInboxOf(home, "s-1", "/run/cc/"+p+".sock"); !got {
		t.Fatal("the registry's own socket of s-1 is refused")
	}
	for _, tc := range [][2]string{{"s-2", "/run/cc/" + p + ".sock"}, {"s-1", "/from/hook.sock"}} {
		if ClaudeInboxOf(home, tc[0], tc[1]) {
			t.Fatalf("%s's inbox %s accepted", tc[0], tc[1])
		}
	}

	// an unknown wire version is not guessed at
	writeFile(t, filepath.Join(home, "sessions", p+".json"),
		`{"pid":`+p+`,"sessionId":"s-1","peerProtocol":7,"messagingSocketPath":"/x.sock"}`)
	if _, _, err := d.inbox(s); err == nil || !strings.Contains(err.Error(), "protocol 7") {
		t.Fatalf("protocol 7 = %v", err)
	}
}

func TestInboxFrames(t *testing.T) {
	frames, err := InboxFrames("tok", "m-1", "hello")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(frames), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %q", lines)
	}
	var auth, msg map[string]any
	_ = json.Unmarshal([]byte(lines[0]), &auth)
	_ = json.Unmarshal([]byte(lines[1]), &msg)
	if auth["type"] != "auth" || auth["token"] != "tok" {
		t.Fatalf("auth = %v", auth)
	}
	inner := msg["message"].(map[string]any)
	if msg["type"] != "user" || msg["msg_id"] != "m-1" || inner["role"] != "user" || inner["content"] != "hello" || msg["uuid"] == "" {
		t.Fatalf("message = %v", msg)
	}
	if frames, _ := InboxFrames("", "m", "x"); strings.Count(string(frames), "\n") != 1 {
		t.Fatal("no auth line expected without a token")
	}
	if _, err := InboxFrames("", "m", strings.Repeat("x", maxInboxLine)); err == nil {
		t.Fatal("oversized message accepted")
	}
}

func TestTranscriptHas(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	marker := MessageMarker("msg-1")
	if found, _ := transcriptHas(path, 0, marker); found {
		t.Fatal("found in a missing file")
	}
	writeFile(t, path, `{"type":"user","message":{"content":"before"}}`+"\n")
	offset := transcriptSize(path)
	found, next := transcriptHas(path, offset, marker)
	if found || next > offset {
		t.Fatalf("found=%v next=%d", found, next)
	}
	data, _ := json.Marshal(map[string]string{"content": marker + " hi"})
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.Write(append(data, '\n'))
	f.Close()
	if found, _ := transcriptHas(path, next, marker); !found {
		t.Fatal("marker not found")
	}
	// a replaced, shorter file is scanned from the start
	writeFile(t, path, marker)
	if found, _ := transcriptHas(path, 10_000, marker); !found {
		t.Fatal("marker in a replaced file not found")
	}
}

// A Claude Code session registered without a pid (by the mod, after the
// person signed in) takes its process from Claude Code's registry, so it
// ends with its process and the MCP server finds it by its ancestors.
func TestClaudeSessionWithoutPIDTakesTheRegistrys(t *testing.T) {
	h := startHelper(t, fake.New(t), nil)
	pid := strconv.Itoa(os.Getpid())
	writeFile(t, filepath.Join(h.dir, "claude", "sessions", pid+".json"), `{"pid":`+pid+`,"sessionId":"c-9","peerProtocol":1,"messagingSocketPath":"/run/cc/9.sock"}`)
	h.register(t, api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "c-9"})
	var hs api.HelperSession
	if err := h.local.Do(context.Background(), "GET", "/v1/sessions/resolve?pids="+pid, nil, &hs); err != nil || hs.HarnessSessionID != "c-9" {
		t.Fatalf("resolve by pid = %+v, %v", hs, err)
	}
}
