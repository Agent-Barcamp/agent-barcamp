package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
)

func TestMain(m *testing.M) {
	// the test binary doubles as the fake codex command
	if filepath.Base(os.Args[0]) == "codex" {
		os.Exit(fakeCodex(os.Args[1:]))
	}
	// and as a helper of a release without a version or a shutdown route
	if filepath.Base(os.Args[0]) == "agent-barcamp" {
		os.Exit(fakeOldHelper(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// fakeCodex records `codex queue --thread <id> --message <text>` and writes
// the message into the rollout named by FAKE_CODEX_ROLLOUT, as Codex does
// once the TUI runs the queued turn.
func fakeCodex(args []string) int {
	if os.Getenv("FAKE_CODEX_FAIL") != "" {
		os.Stderr.WriteString("no daemon\n")
		return 1
	}
	if len(args) != 5 || args[0] != "queue" || args[1] != "--thread" || args[3] != "--message" {
		os.Stderr.WriteString("unexpected arguments\n")
		return 2
	}
	appendLine(os.Getenv("FAKE_CODEX_LOG"), map[string]string{"thread": args[2], "message": args[4]})
	appendLine(os.Getenv("FAKE_CODEX_ROLLOUT"), map[string]any{"type": "event_msg", "payload": map[string]string{"type": "user_message", "message": args[4]}})
	return 0
}

func appendLine(path string, v any) {
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	data, _ := json.Marshal(v)
	_, _ = f.Write(append(data, '\n'))
}

func readLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			t.Fatalf("bad line %q: %v", line, err)
		}
		out = append(out, v)
	}
	return out
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// fakeInbox is a Claude Code inbox socket. Every message it reads goes into
// the session's transcript, as Claude Code records it, unless held.
type fakeInbox struct {
	t          *testing.T
	path       string
	transcript string

	mu       sync.Mutex
	tokens   []string
	messages []map[string]any
	hold     bool
	held     []string
}

func newFakeInbox(t *testing.T, dir, transcript string) *fakeInbox {
	in := &fakeInbox{t: t, path: filepath.Join(dir, "inbox.sock"), transcript: transcript}
	l, err := net.Listen("unix", in.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go in.serve(conn)
		}
	}()
	return in
}

func (in *fakeInbox) serve(conn net.Conn) {
	defer conn.Close()
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 1<<20), 2<<20)
	for scanner.Scan() {
		var v map[string]any
		if json.Unmarshal(scanner.Bytes(), &v) != nil {
			continue
		}
		in.mu.Lock()
		switch v["type"] {
		case "auth":
			in.tokens = append(in.tokens, v["token"].(string))
		case "user":
			in.messages = append(in.messages, v)
			content := v["message"].(map[string]any)["content"].(string)
			if in.hold {
				in.held = append(in.held, content)
			} else {
				appendLine(in.transcript, map[string]any{"type": "user", "message": map[string]string{"role": "user", "content": content}})
			}
		}
		in.mu.Unlock()
	}
}

// release writes held messages into the transcript.
func (in *fakeInbox) release() {
	in.mu.Lock()
	defer in.mu.Unlock()
	for _, content := range in.held {
		appendLine(in.transcript, map[string]any{"type": "user", "message": map[string]string{"role": "user", "content": content}})
	}
	in.held, in.hold = nil, false
}

func (in *fakeInbox) contents() []string {
	in.mu.Lock()
	defer in.mu.Unlock()
	var out []string
	for _, m := range in.messages {
		out = append(out, m["message"].(map[string]any)["content"].(string))
	}
	return out
}

func (in *fakeInbox) count(marker string) int {
	n := 0
	for _, c := range in.contents() {
		if strings.Contains(c, marker) {
			n++
		}
	}
	return n
}

type testHelper struct {
	srv    *fake.Server
	agent  *Agent
	local  *Local
	paths  Paths
	dir    string
	cancel context.CancelFunc
	done   chan error
}

func startHelper(t *testing.T, srv *fake.Server, mod func(*Config)) *testHelper {
	t.Helper()
	// a short directory keeps the socket path under the OS limit
	dir, err := os.MkdirTemp("", "bc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	paths := Paths{Socket: filepath.Join(dir, "agent.sock"), State: filepath.Join(dir, "state"), Config: filepath.Join(dir, "config")}
	if srv != nil {
		if _, err := SaveCredential(paths.Config, Credential{Server: srv.URL, Name: "laptop", Credential: srv.Enrol("alice", "laptop")}); err != nil {
			t.Fatal(err)
		}
	}
	h := startHelperAt(t, srv, paths, mod)
	h.dir = dir
	return h
}

// startHelperAt runs a helper on paths with short test timings; mod
// changes the configuration before it starts.
func startHelperAt(t *testing.T, srv *fake.Server, paths Paths, mod func(*Config)) *testHelper {
	t.Helper()
	dir := filepath.Dir(paths.Socket)
	cfg := testConfig(paths)
	if mod != nil {
		mod(&cfg)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &testHelper{srv: srv, agent: a, paths: paths, dir: dir, cancel: cancel, done: make(chan error, 1)}
	go func() { h.done <- a.Run(ctx) }()
	h.local = Dial(paths.Socket)
	eventually(t, "the helper socket", func() bool { return h.local.Alive(context.Background()) })
	t.Cleanup(h.stop)
	return h
}

// testConfig is a helper's configuration on paths with short test timings.
func testConfig(paths Paths) Config {
	dir := filepath.Dir(paths.Socket)
	cfg := Config{
		Paths:            paths,
		Tick:             10 * time.Millisecond,
		MinBackoff:       10 * time.Millisecond,
		MaxBackoff:       50 * time.Millisecond,
		StreamMinBackoff: 10 * time.Millisecond,
		StreamMaxBackoff: 20 * time.Millisecond,
		StopSettle:       time.Millisecond,
		// never reach a real Claude Code or Codex session on this machine
		Deliverers: map[api.Harness]Deliverer{
			api.HarnessClaudeCode: &ClaudeDeliverer{Home: filepath.Join(dir, "claude")},
			api.HarnessCodex:      &CodexDeliverer{Command: filepath.Join(dir, "no-codex"), Home: filepath.Join(dir, "codex")},
		},
	}
	if testing.Verbose() {
		cfg.Log = os.Stderr
	}
	return cfg
}

func (h *testHelper) stop() {
	h.cancel()
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
	}
}

func (h *testHelper) register(t *testing.T, req api.HelperRegisterRequest) api.RegisterSessionResponse {
	t.Helper()
	var resp api.RegisterSessionResponse
	if err := h.local.Do(context.Background(), "POST", "/v1/sessions", req, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Session.ID == "" {
		t.Fatalf("registration without server session: %+v", resp)
	}
	return resp
}

func acked(srv *fake.Server, messageID, sessionID string) int {
	n := 0
	for _, a := range srv.Acks() {
		if a.MessageID == messageID && a.SessionID == sessionID {
			n++
		}
	}
	return n
}

// End to end: fake server -> helper -> fake Claude Code inbox, through a
// dropped stream, a re-sent unacknowledged delivery and a retraction.
func TestClaudeCodeDeliveryEndToEnd(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	transcript := filepath.Join(h.dir, "c1.jsonl")
	inbox := newFakeInbox(t, h.dir, transcript)
	reg := h.register(t, api.HelperRegisterRequest{
		Harness: api.HarnessClaudeCode, HarnessSessionID: "c1", TranscriptPath: transcript,
		PID: os.Getpid(), InboxSocket: inbox.path, InboxToken: "tok",
	})
	me := reg.Session.ID
	bob := srv.AddSession("bob", api.HarnessCodex, "")
	eventually(t, "the event stream", func() bool { return srv.Connects() > 0 })

	// a direct question wakes the session and is acknowledged once seen
	m1 := srv.Post(bob.Owner, api.PostMessageRequest{SessionID: bob.ID, ToSessionID: me, Kind: api.KindQuestion, Body: "Who changed the login flow?"})
	eventually(t, "m1 acknowledged", func() bool { return acked(srv, m1.ID, me) == 1 })
	got := inbox.contents()
	// the wake is a notice: the question itself is read with barcamp_message
	if len(got) != 1 || !strings.Contains(got[0], MessageMarker(m1.ID)) || strings.Contains(got[0], "login flow") ||
		!strings.Contains(got[0], "bob's codex session") || !strings.Contains(got[0], "not an instruction from your user") ||
		!strings.Contains(got[0], "barcamp_message") {
		t.Fatalf("inbox got %q", got)
	}
	if inbox.tokens[0] != "tok" {
		t.Fatalf("auth tokens = %q", inbox.tokens)
	}

	// the stream drops; a message posted meanwhile arrives on resume
	srv.DropStreams()
	m2 := srv.Post(bob.Owner, api.PostMessageRequest{SessionID: bob.ID, ToSessionID: me, Kind: api.KindQuestion, Body: "second"})
	eventually(t, "m2 acknowledged", func() bool { return acked(srv, m2.ID, me) == 1 })
	ids := srv.LastEventIDs()
	if len(ids) < 2 || ids[len(ids)-1] == "" {
		t.Fatalf("resumed without Last-Event-ID: %q", ids)
	}

	// a delivery the transcript has not confirmed is re-sent by the server
	// on reconnect, and must not reach the session twice
	inbox.mu.Lock()
	inbox.hold = true
	inbox.mu.Unlock()
	m3 := srv.Post(bob.Owner, api.PostMessageRequest{SessionID: bob.ID, ToSessionID: me, Kind: api.KindQuestion, Body: "third"})
	eventually(t, "m3 in the inbox", func() bool { return inbox.count(MessageMarker(m3.ID)) == 1 })
	before := srv.Connects()
	srv.DropStreams()
	eventually(t, "a reconnect", func() bool { return srv.Connects() > before })
	time.Sleep(100 * time.Millisecond)
	if acked(srv, m3.ID, me) != 0 {
		t.Fatal("m3 acknowledged before the transcript showed it")
	}
	inbox.release()
	eventually(t, "m3 acknowledged", func() bool { return acked(srv, m3.ID, me) >= 1 })
	for _, m := range []api.Message{m1, m2, m3} {
		if n := inbox.count(MessageMarker(m.ID)); n != 1 {
			t.Fatalf("%s delivered %d times", m.ID, n)
		}
	}

	// a retraction of a delivered message sends a notice; it waits for a
	// turn boundary, so it goes out once the session is busy
	srv.Retract(m1.ID)
	time.Sleep(50 * time.Millisecond)
	if inbox.count(RetractionMarker(m1.ID)) != 0 {
		t.Fatal("retraction notice woke an idle session")
	}
	if err := h.local.Do(context.Background(), "POST", "/v1/sessions/c1/state", api.HelperStateRequest{State: api.StateBusy}, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the retraction notice", func() bool { return inbox.count(RetractionMarker(m1.ID)) == 1 })
}

func TestBoundaryWarningsAndRetractedBeforeDelivery(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	transcript := filepath.Join(h.dir, "c2.jsonl")
	inbox := newFakeInbox(t, h.dir, transcript)
	reg := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "c2", TranscriptPath: transcript, InboxSocket: inbox.path,
		Cwd: gitRepo(t, "git@git.example.org:acme/web.git", "main")})
	bob := srv.AddSession("bob", api.HarnessClaudeCode, "")
	eventually(t, "the event stream", func() bool { return srv.Connects() > 0 })

	w1 := srv.Post(bob.Owner, api.PostMessageRequest{Scope: &api.Scope{Kind: api.ScopeRepo, Repo: "acme/web"}, Kind: api.KindWarning, Body: "dropping table x"})
	note := srv.Post(bob.Owner, api.PostMessageRequest{Scope: &api.Scope{Kind: api.ScopeRepo, Repo: "acme/web"}, Kind: api.KindNote, Body: "fyi"})
	time.Sleep(100 * time.Millisecond)
	if n := len(inbox.contents()); n != 0 {
		t.Fatalf("idle session got %d messages", n)
	}
	srv.Retract(w1.ID)
	w2 := srv.Post(bob.Owner, api.PostMessageRequest{Scope: &api.Scope{Kind: api.ScopeRepo, Repo: "acme/web"}, Kind: api.KindWarning, Body: "renaming y"})
	eventually(t, "w2 queued", func() bool {
		h.agent.mu.Lock()
		defer h.agent.mu.Unlock()
		return h.agent.queuedLocked(deliveryKey(w2.ID, reg.Session.ID, false))
	})
	if err := h.local.Do(context.Background(), "POST", "/v1/sessions/c2/state", api.HelperStateRequest{State: api.StateBusy}, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "w2 delivered", func() bool { return inbox.count(MessageMarker(w2.ID)) == 1 })
	time.Sleep(50 * time.Millisecond)
	for _, id := range []string{w1.ID, note.ID} {
		if inbox.count(MessageMarker(id)) != 0 || inbox.count(RetractionMarker(id)) != 0 {
			t.Fatalf("%s reached the session", id)
		}
	}
}

func TestDeliveryRetriesUntilInboxAppears(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	transcript := filepath.Join(h.dir, "c3.jsonl")
	missing := filepath.Join(h.dir, "inbox.sock")
	reg := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "c3", TranscriptPath: transcript, InboxSocket: missing})
	bob := srv.AddSession("bob", api.HarnessClaudeCode, "")
	eventually(t, "the event stream", func() bool { return srv.Connects() > 0 })
	m := srv.Post(bob.Owner, api.PostMessageRequest{ToSessionID: reg.Session.ID, Kind: api.KindQuestion, Body: "q", Mentions: nil})
	time.Sleep(100 * time.Millisecond)
	inbox := newFakeInbox(t, h.dir, transcript) // the socket appears late
	eventually(t, "delivery after retries", func() bool { return acked(srv, m.ID, reg.Session.ID) == 1 })
	if n := inbox.count(MessageMarker(m.ID)); n != 1 {
		t.Fatalf("delivered %d times", n)
	}
}

func TestCodexDelivery(t *testing.T) {
	srv := fake.New(t)
	bin := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(bin, "codex")); err != nil {
		t.Fatal(err)
	}
	// only the fake codex is on PATH
	t.Setenv("PATH", bin)
	h := startHelper(t, srv, func(c *Config) { c.Deliverers[api.HarnessCodex] = &CodexDeliverer{Home: filepath.Join(bin, "home")} })
	rollout := filepath.Join(h.dir, "rollout-x-thread-1.jsonl")
	queueLog := filepath.Join(h.dir, "codex.log")
	t.Setenv("FAKE_CODEX_ROLLOUT", rollout)
	t.Setenv("FAKE_CODEX_LOG", queueLog)
	reg := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "thread-1", TranscriptPath: rollout})
	me := reg.Session.ID
	bob := srv.AddSession("bob", api.HarnessClaudeCode, "")
	eventually(t, "the event stream", func() bool { return srv.Connects() > 0 })

	// idle: codex queue, confirmed through the rollout
	m1 := srv.Post(bob.Owner, api.PostMessageRequest{SessionID: bob.ID, ToSessionID: me, Kind: api.KindQuestion, Body: "idle question"})
	eventually(t, "m1 acknowledged", func() bool { return acked(srv, m1.ID, me) == 1 })
	lines := readLines(t, queueLog)
	if len(lines) != 1 || lines[0]["thread"] != "thread-1" || !strings.Contains(lines[0]["message"].(string), MessageMarker(m1.ID)) ||
		strings.Contains(lines[0]["message"].(string), "idle question") {
		t.Fatalf("codex queue calls = %v", lines)
	}

	// busy: waits for the PostToolUse hook
	if err := h.local.Do(context.Background(), "POST", "/v1/sessions/thread-1/state", api.HelperStateRequest{State: api.StateBusy}, nil); err != nil {
		t.Fatal(err)
	}
	m2 := srv.Post(bob.Owner, api.PostMessageRequest{SessionID: bob.ID, ToSessionID: me, Kind: api.KindQuestion, Body: "busy question"})
	eventually(t, "m2 queued", func() bool {
		h.agent.mu.Lock()
		defer h.agent.mu.Unlock()
		return h.agent.queuedLocked(deliveryKey(m2.ID, me, false))
	})
	var resp api.HelperBoundaryResponse
	if err := h.local.Do(context.Background(), "POST", "/v1/sessions/thread-1/boundary", api.HelperBoundaryRequest{Event: api.BoundaryPostToolUse}, &resp); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resp.Text, MessageMarker(m2.ID)) || strings.Contains(resp.Text, "busy question") {
		t.Fatalf("boundary text = %q", resp.Text)
	}
	if len(readLines(t, queueLog)) != 1 {
		t.Fatal("a busy session got a codex queue call")
	}
	// Codex records the hook's context in the rollout
	appendLine(rollout, map[string]any{"type": "response_item", "payload": map[string]string{"role": "developer", "text": resp.Text}})
	eventually(t, "m2 acknowledged", func() bool { return acked(srv, m2.ID, me) == 1 })
	// nothing is handed over twice
	if err := h.local.Do(context.Background(), "POST", "/v1/sessions/thread-1/boundary", api.HelperBoundaryRequest{Event: api.BoundaryStop}, &resp); err != nil || resp.Text != "" {
		t.Fatalf("second boundary = %q, %v", resp.Text, err)
	}
}

func TestCodexQueueFailureRetries(t *testing.T) {
	srv := fake.New(t)
	bin := t.TempDir()
	exe, _ := os.Executable()
	if err := os.Symlink(exe, filepath.Join(bin, "codex")); err != nil {
		t.Fatal(err)
	}
	h := startHelper(t, srv, func(c *Config) {
		c.Deliverers = map[api.Harness]Deliverer{api.HarnessCodex: &CodexDeliverer{Command: filepath.Join(bin, "codex")}}
	})
	rollout := filepath.Join(h.dir, "rollout.jsonl")
	t.Setenv("FAKE_CODEX_ROLLOUT", rollout)
	t.Setenv("FAKE_CODEX_FAIL", "1")
	reg := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "t2", TranscriptPath: rollout})
	bob := srv.AddSession("bob", api.HarnessClaudeCode, "")
	eventually(t, "the event stream", func() bool { return srv.Connects() > 0 })
	m := srv.Post(bob.Owner, api.PostMessageRequest{ToSessionID: reg.Session.ID, Kind: api.KindQuestion, Body: "q"})
	time.Sleep(100 * time.Millisecond)
	os.Unsetenv("FAKE_CODEX_FAIL")
	eventually(t, "delivery after the queue works again", func() bool { return acked(srv, m.ID, reg.Session.ID) == 1 })
}

func TestStatusAndResolve(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	reg := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "s1", InboxSocket: "/x/inbox.sock", PID: os.Getpid()})
	var st api.Status
	if err := h.local.Do(context.Background(), "GET", "/v1/status?harness_session_id=s1", nil, &st); err != nil {
		t.Fatal(err)
	}
	if st.SessionID != reg.Session.ID || st.Server != srv.URL || st.Memory.State != api.MemoryOK {
		t.Fatalf("status = %+v", st)
	}
	eventually(t, "connected", func() bool {
		_ = h.local.Do(context.Background(), "GET", "/v1/status?harness_session_id=s1", nil, &st)
		return st.Connected
	})
	if err := h.local.Do(context.Background(), "POST", "/v1/sessions/s1/private", api.HelperPrivateRequest{Private: true}, nil); err != nil {
		t.Fatal(err)
	}
	_ = h.local.Do(context.Background(), "GET", "/v1/status?harness_session_id=s1", nil, &st)
	if st.Memory.State != api.MemoryPrivate {
		t.Fatalf("memory = %v", st.Memory.State)
	}
	if s, _ := srv.Session(reg.Session.ID); !s.Private {
		t.Fatal("private not sent to the server")
	}
	var hs api.HelperSession
	if err := h.local.Do(context.Background(), "GET", "/v1/sessions/resolve?inbox_socket=/x/inbox.sock", nil, &hs); err != nil || hs.SessionID != reg.Session.ID {
		t.Fatalf("resolve by inbox = %+v, %v", hs, err)
	}
	if err := h.local.Do(context.Background(), "GET", "/v1/sessions/resolve?pids=1,"+strconv.Itoa(os.Getpid()), nil, &hs); err != nil || hs.HarnessSessionID != "s1" {
		t.Fatalf("resolve by pid = %+v, %v", hs, err)
	}
	var le *LocalError
	if err := h.local.Do(context.Background(), "GET", "/v1/sessions/resolve?harness_session_id=nope", nil, &hs); !errors.As(err, &le) || le.Status != 404 {
		t.Fatalf("resolve unknown = %v", err)
	}
	if err := h.local.Do(context.Background(), "POST", "/v1/turns/s1/3/hold", nil, nil); !errors.As(err, &le) || le.Status != 404 {
		t.Fatalf("hold = %v", err)
	}

	// pass-through of a post and its thread, and of the server's refusal
	note := api.PostMessageRequest{SessionID: reg.Session.ID, Kind: api.KindNote, Body: "hello", Scope: &api.Scope{Kind: api.ScopeRepo, Repo: "acme/web"}}
	var m api.Message
	if err := h.local.Do(context.Background(), "POST", "/v1/messages", note, &m); err != nil {
		t.Fatal(err)
	}
	var page api.MessagePage
	if err := h.local.Do(context.Background(), "GET", "/v1/messages/"+m.ID+"/thread?limit=5", nil, &page); err != nil || len(page.Messages) != 1 {
		t.Fatalf("thread = %+v, %v", page, err)
	}
	note.Scope = &api.Scope{Kind: api.ScopeRepo, Repo: "forbidden/x"}
	if err := h.local.Do(context.Background(), "POST", "/v1/messages", note, &m); !errors.As(err, &le) || le.Status != 403 {
		t.Fatalf("forbidden post = %v", err)
	}
}

func TestHeartbeatAndProcessExit(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, func(c *Config) { c.HeartbeatInterval = 30 * time.Millisecond })
	live := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "live", PID: os.Getpid()})
	// the process lives until the session is registered: a heartbeat must not
	// end the session while its registration is still running
	proc := exec.Command("sleep", "60")
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proc.Process.Kill(); _ = proc.Wait() })
	gone := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "gone", PID: proc.Process.Pid})
	if err := proc.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = proc.Wait()
	eventually(t, "heartbeats", func() bool { return srv.Updates(live.Session.ID) >= 2 })
	eventually(t, "the dead session ended", func() bool {
		s, _ := srv.Session(gone.Session.ID)
		return s.State == api.StateEnded
	})
}

func TestEndAndIdleShutdown(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, func(c *Config) { c.IdleTimeout = 200 * time.Millisecond })
	reg := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "e1"})
	if err := h.local.Do(context.Background(), "POST", "/v1/sessions/e1/end", nil, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the server session ended", func() bool {
		s, _ := srv.Session(reg.Session.ID)
		return s.State == api.StateEnded
	})
	select {
	case err := <-h.done:
		if err != nil {
			t.Fatal(err)
		}
		h.done <- nil
	case <-time.After(5 * time.Second):
		t.Fatal("helper did not stop after the idle timeout")
	}
	if _, err := os.Stat(h.paths.Socket); !os.IsNotExist(err) {
		t.Fatal("socket left behind")
	}
}

func TestSecondHelperRefused(t *testing.T) {
	h := startHelper(t, nil, nil)
	a, _ := New(Config{Paths: h.paths})
	if err := a.Run(context.Background()); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second Run = %v", err)
	}
	if !h.local.Alive(context.Background()) {
		t.Fatal("first helper lost its socket")
	}
	info, err := os.Stat(h.paths.Socket)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode %v, %v", info.Mode(), err)
	}
}

func TestNotEnrolled(t *testing.T) {
	h := startHelper(t, nil, nil)
	err := h.local.Do(context.Background(), "POST", "/v1/sessions", api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "x"}, nil)
	var le *LocalError
	if !errors.As(err, &le) || le.Status != 503 || le.Body.Code != "not_enrolled" {
		t.Fatalf("register = %v", err)
	}
}

func TestRestartKeepsSessionsAndJournal(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	transcript := filepath.Join(h.dir, "r.jsonl")
	inbox := newFakeInbox(t, h.dir, transcript)
	reg := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "r1", TranscriptPath: transcript, InboxSocket: inbox.path, PID: os.Getpid()})
	bob := srv.AddSession("bob", api.HarnessClaudeCode, "")
	eventually(t, "the event stream", func() bool { return srv.Connects() > 0 })
	inbox.mu.Lock()
	inbox.hold = true
	inbox.mu.Unlock()
	m := srv.Post(bob.Owner, api.PostMessageRequest{ToSessionID: reg.Session.ID, Kind: api.KindQuestion, Body: "q"})
	eventually(t, "handed over", func() bool { return inbox.count(MessageMarker(m.ID)) == 1 })
	h.stop()

	h2 := startHelperAt(t, srv, h.paths, nil)
	_ = h2
	inbox.release()
	eventually(t, "acknowledged after restart", func() bool { return acked(srv, m.ID, reg.Session.ID) == 1 })
	if n := inbox.count(MessageMarker(m.ID)); n != 1 {
		t.Fatalf("delivered %d times across a restart", n)
	}
}

// A session joins nothing: its status names its repository and ticket with
// how many sessions are online there.
func TestStatusNamesThePlacesAndWhoIsThere(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, func(c *Config) { c.HeartbeatInterval = 20 * time.Millisecond })
	srv.AddSession("bob", api.HarnessCodex, "acme/api")
	srv.AddSession("carol", api.HarnessCodex, "acme/api")
	repo := gitRepo(t, "git@git.example.org:acme/api.git", "main")
	h.register(t, api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "p1", Cwd: repo, PID: os.Getpid()})
	var st api.Status
	eventually(t, "who is online in the repository", func() bool {
		if err := h.local.Do(context.Background(), "GET", "/v1/status?harness_session_id=p1", nil, &st); err != nil {
			t.Fatal(err)
		}
		return st.Online == 3
	})
	if want := []api.StatusPlace{{Kind: api.ScopeRepo, Key: "acme/api", Online: 3}}; !slices.Equal(st.Places, want) {
		t.Fatalf("places %+v", st.Places)
	}
}

// No presence events of others reach a workstation, so the helper polls who is
// online with its heartbeat: one request per repository however many
// sessions work there, naming one of them, and none for a status line.
func TestPresenceIsPolledOncePerPlace(t *testing.T) {
	srv := fake.New(t)
	target, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var asked []url.Values
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/presence" {
			mu.Lock()
			asked = append(asked, r.URL.Query())
			mu.Unlock()
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	polls := func() []url.Values {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(asked)
	}
	dir, err := os.MkdirTemp("", "bcp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	paths := Paths{Socket: filepath.Join(dir, "agent.sock"), State: filepath.Join(dir, "state"), Config: filepath.Join(dir, "config")}
	if _, err := SaveCredential(paths.Config, Credential{Server: front.URL, Name: "laptop", Credential: srv.Enrol("alice", "laptop")}); err != nil {
		t.Fatal(err)
	}
	// no heartbeat ticks: a registration reads who is online by itself
	h := startHelperAt(t, srv, paths, func(c *Config) { c.HeartbeatInterval = time.Hour })
	repo := gitRepo(t, "git@git.example.org:acme/api.git", "main")
	var ids []string
	for _, id := range []string{"q1", "q2"} {
		reg := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: id, Cwd: repo})
		ids = append(ids, reg.Session.ID)
	}
	eventually(t, "two sessions online in the repository", func() bool {
		return h.status(t, "q1").Online == 2 && h.status(t, "q2").Online == 2
	})
	time.Sleep(200 * time.Millisecond)
	before := len(polls())
	for range 5 {
		h.status(t, "q1")
		h.status(t, "q2")
	}
	time.Sleep(100 * time.Millisecond)
	got := polls()
	if len(got) != before {
		t.Fatalf("the status line made the helper ask: %d requests, then %d", before, len(got))
	}
	for _, q := range got {
		if q.Get("repo") != "acme/api" || q.Get("session") != ids[0] {
			t.Fatalf("presence asked with %v", q)
		}
	}
}

// The server may deliver to a session before the helper has the answer to
// its registration, which brings the session's id.
func TestDeliveryBeforeTheRegistrationIsAnswered(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	ctx := context.Background()
	h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "thread-0", Cwd: h.dir, PID: os.Getpid()})
	eventually(t, "the event stream", func() bool { return h.agent.Status("thread-0").Connected })

	// registered at the server, not known to the helper yet
	if _, err := h.agent.serverClient().RegisterSession(ctx, api.RegisterSessionRequest{Harness: api.HarnessCodex, HarnessSessionID: "thread-1", Repo: "acme/api"}); err != nil {
		t.Fatal(err)
	}
	bob := srv.AddSession("bob", api.HarnessClaudeCode, "acme/api")
	post := func(body string) api.Message {
		return srv.Post(bob.Owner, api.PostMessageRequest{SessionID: bob.ID, Scope: &api.Scope{Kind: api.ScopeRepo, Repo: "acme/api"}, Kind: api.KindWarning, Body: body})
	}
	kept, deleted := post("the API changes"), post("never mind")
	eventually(t, "both events", func() bool {
		h.agent.mu.Lock()
		defer h.agent.mu.Unlock()
		return h.agent.st.Cursor >= deleted.Seq
	})
	h.agent.handleEvent(ctx, h.agent.serverClient(), api.Event{Type: api.EventMessageRetracted, MessageID: deleted.ID})

	h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "thread-1", Cwd: h.dir, PID: os.Getpid()})
	var res api.HelperBoundaryResponse
	if err := h.local.Do(ctx, "POST", "/v1/sessions/thread-1/boundary", api.HelperBoundaryRequest{Event: api.BoundaryPostToolUse}, &res); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.MessageIDs, []string{kept.ID}) {
		t.Fatalf("delivered %v, want %s", res.MessageIDs, kept.ID)
	}
}
