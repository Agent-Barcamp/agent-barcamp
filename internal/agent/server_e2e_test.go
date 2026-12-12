package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client"
	"github.com/Agent-Barcamp/agent-barcamp/internal/fanout"
	"github.com/Agent-Barcamp/agent-barcamp/internal/providers"
	"github.com/Agent-Barcamp/agent-barcamp/internal/scan"
	"github.com/Agent-Barcamp/agent-barcamp/internal/server"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
	"github.com/Agent-Barcamp/agent-barcamp/internal/testdb"
)

// realServer starts the real server on a fresh test database, with dev
// auth and every acme/** repository readable by the group acme-devs; deps
// adds collaborators such as a scanner.
func realServer(t *testing.T, deps ...func(*server.Deps)) *httptest.Server {
	t.Helper()
	url := testdb.URL(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	pool, err := store.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	fan := fanout.NewPostgres(pool, log)
	st := store.New(pool, fan)
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsurePartitions(ctx, time.Now(), 2); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = fan.Run(ctx) }()
	<-fan.Ready()
	access, err := providers.NewStatic(providers.StaticConfig{Rules: []providers.StaticRule{{Groups: []string{"acme-devs"}, Repos: []string{"acme/**"}}}})
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := providers.NewPattern(providers.DefaultKeyPattern)
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Config{
		DevAuth: true, GeneralRoom: "general", RoomLimit: 10, OperatorsGroup: "ops", AdminsGroup: "admins",
		TaskIdleClose: 14 * 24 * time.Hour, TaskRetention: 30 * 24 * time.Hour, RepoRetention: 90 * 24 * time.Hour,
		DirectRetention: 30 * 24 * time.Hour, TombstoneRetention: 365 * 24 * time.Hour, MaintenanceInterval: time.Hour,
		TurnRetention: 90 * 24 * time.Hour, SummaryRetention: 365 * 24 * time.Hour, AccessLogRetention: 365 * 24 * time.Hour,
		MaxTurnSize: 8 << 20, ScannerTimeout: 10 * time.Second, SummarizerMaxInput: 100_000,
	}, func() server.Deps {
		d := server.Deps{Store: st, Fanout: fan, Access: access, Tasks: tasks, Log: log}
		for _, f := range deps {
			f(&d)
		}
		return d
	}())
	srv.StartJobs(ctx)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.CloseClientConnections()
		ts.Close()
		cancel()
		<-done
		pool.Close()
	})
	return ts
}

func gitRepo(t *testing.T, remote, branch string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", branch)
	gitIn(t, dir, "remote", "add", "origin", remote)
	return dir
}

// gitIn runs git in dir without the user's configuration.
func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(cmd.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// End to end against the real server and PostgreSQL: enrolment, session
// registration into the repository's room, a question from another
// person's session delivered into a fake Claude Code inbox and
// acknowledged, a resumed stream after the server dropped it, and no
// duplicate delivery.
func TestEndToEndWithRealServer(t *testing.T) {
	ts := realServer(t)
	dir, err := os.MkdirTemp("", "bce")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	paths := Paths{Socket: filepath.Join(dir, "agent.sock"), State: filepath.Join(dir, "state"), Config: filepath.Join(dir, "config")}
	if _, err := Enrol(context.Background(), EnrolOptions{Server: ts.URL, Name: "laptop", DevPerson: "alice:acme-devs", ConfigDir: paths.Config}); err != nil {
		t.Fatal(err)
	}
	h := startHelperAt(t, nil, paths, nil)
	transcript := filepath.Join(dir, "s.jsonl")
	inbox := newFakeInbox(t, dir, transcript)
	repo := gitRepo(t, "git@git.example.org:acme/api.git", "feat/PROJ-12-login")
	var reg api.RegisterSessionResponse
	if err := h.local.Do(context.Background(), "POST", "/v1/sessions", api.HelperRegisterRequest{
		Harness: api.HarnessClaudeCode, HarnessSessionID: "c-real", TranscriptPath: transcript, Cwd: repo,
		PID: os.Getpid(), InboxSocket: inbox.path,
	}, &reg); err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, r := range reg.Rooms {
		kinds = append(kinds, string(r.Kind)+" "+r.Key)
	}
	// without any configuration: branch and workstation, no ticket
	if reg.Session.Repo != "acme/api" || !slices.Equal(names(reg.Session.Attributes), []string{"branch=feat/PROJ-12-login", "workstation=laptop"}) ||
		strings.Join(kinds, ",") != "repo acme/api" {
		t.Fatalf("registration = %+v, rooms %v", reg.Session, kinds)
	}

	// bob's session on another workstation asks alice's session directly
	bob := client.New(ts.URL, "dev:bob:acme-devs")
	// the test drops every connection of the server; bob must not reuse one
	bob.HTTP = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	ctx := context.Background()
	bobReg, err := bob.RegisterSession(ctx, api.RegisterSessionRequest{Harness: api.HarnessCodex, HarnessSessionID: "b-1", Repo: "acme/api"})
	if err != nil {
		t.Fatal(err)
	}
	waitConnected := func() {
		eventually(t, "the helper's event stream", func() bool { return h.agent.Status("c-real").Connected })
	}
	waitConnected()
	m1, err := bob.PostMessage(ctx, api.PostMessageRequest{SessionID: bobReg.Session.ID, ToSessionID: reg.Session.ID, Kind: api.KindQuestion, Body: "Who changed the login flow?"}, "")
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "delivery of m1", func() bool { return inbox.count(MessageMarker(m1.ID)) == 1 })
	// the wake names the question; its text reaches the session only as the
	// result of the lookup barcamp_message makes, and barcamp_inbox lists it
	if c := inbox.contents()[0]; !strings.Contains(c, "codex session") || strings.Contains(c, "login flow") ||
		!strings.Contains(c, `barcamp_message "`+m1.ID+`"`) {
		t.Fatalf("notice = %q", c)
	}
	var read api.MessageLookup
	if err := h.local.Do(ctx, "GET", "/v1/messages/"+m1.ID, nil, &read); err != nil || read.Body != "Who changed the login flow?" {
		t.Fatalf("barcamp_message's lookup = %+v, %v", read, err)
	}
	var waiting api.Inbox
	if err := h.local.Do(ctx, "GET", "/v1/inbox?session="+reg.Session.ID, nil, &waiting); err != nil ||
		!slices.ContainsFunc(waiting.Items, func(it api.InboxItem) bool { return it.ID == m1.ID && it.Body == "Who changed the login flow?" }) {
		t.Fatalf("barcamp_inbox's lookup = %+v, %v", waiting, err)
	}
	eventually(t, "m1 acknowledged", func() bool {
		h.agent.mu.Lock()
		defer h.agent.mu.Unlock()
		e := h.agent.st.Journal[deliveryKey(m1.ID, reg.Session.ID, false)]
		return e != nil && e.State == journalAcked
	})

	// the server drops every stream; a message posted meanwhile arrives on
	// resume, and m1, acknowledged, is not delivered again
	ts.CloseClientConnections()
	m2, err := bob.PostMessage(ctx, api.PostMessageRequest{SessionID: bobReg.Session.ID, ToSessionID: reg.Session.ID, Kind: api.KindQuestion, Body: "And why?"}, "")
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "delivery of m2 after resume", func() bool { return inbox.count(MessageMarker(m2.ID)) == 1 })

	// an unacknowledged delivery is re-sent on reconnect without moving
	// the cursor back, and still reaches the session once
	inbox.mu.Lock()
	inbox.hold = true
	inbox.mu.Unlock()
	m3, err := bob.PostMessage(ctx, api.PostMessageRequest{SessionID: bobReg.Session.ID, ToSessionID: reg.Session.ID, Kind: api.KindQuestion, Body: "Third?"}, "")
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "m3 handed over", func() bool { return inbox.count(MessageMarker(m3.ID)) == 1 })
	ts.CloseClientConnections()
	time.Sleep(300 * time.Millisecond)
	waitConnected()
	inbox.release()
	eventually(t, "m3 acknowledged", func() bool {
		h.agent.mu.Lock()
		defer h.agent.mu.Unlock()
		e := h.agent.st.Journal[deliveryKey(m3.ID, reg.Session.ID, false)]
		return e != nil && e.State == journalAcked
	})
	for _, id := range []string{m1.ID, m2.ID, m3.ID} {
		if n := inbox.count(MessageMarker(id)); n != 1 {
			t.Fatalf("%s delivered %d times", id, n)
		}
	}

	// a retraction reaches the session as a notice at its next boundary
	if err := bob.DeleteMessage(ctx, m2.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.local.Do(ctx, "POST", "/v1/sessions/c-real/state", api.HelperStateRequest{State: api.StateBusy}, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "retraction notice", func() bool { return inbox.count(RetractionMarker(m2.ID)) == 1 })
}

// The helper looks up messages, sessions, their turns and summaries and
// searches through the real server with the workstation's credential, so
// the server's access rules apply unchanged.
func TestLookupThroughHelperWithRealServer(t *testing.T) {
	ts := realServer(t)
	dir, err := os.MkdirTemp("", "bcl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	paths := Paths{Socket: filepath.Join(dir, "agent.sock"), State: filepath.Join(dir, "state"), Config: filepath.Join(dir, "config")}
	if _, err := Enrol(context.Background(), EnrolOptions{Server: ts.URL, Name: "laptop", DevPerson: "alice:acme-devs", ConfigDir: paths.Config}); err != nil {
		t.Fatal(err)
	}
	h := startHelperAt(t, nil, paths, nil)
	ctx := context.Background()

	bob := client.New(ts.URL, "dev:bob:acme-devs")
	bobReg, err := bob.RegisterSession(ctx, api.RegisterSessionRequest{Harness: api.HarnessCodex, HarnessSessionID: "b-1", Repo: "acme/api"})
	if err != nil {
		t.Fatal(err)
	}
	bobID := bobReg.Session.ID
	var room string
	for _, r := range bobReg.Rooms {
		if r.Kind == api.RoomRepo {
			room = r.ID
		}
	}
	started := time.Now().UTC().Add(-time.Minute)
	if err := bob.Do(ctx, "PUT", "/api/v1/sessions/"+bobID+"/turns/1", api.UploadTurnRequest{TurnSeq: 1, Entries: []api.TranscriptEntry{
		{Key: "a", At: started, Role: "user", Content: "move the queue to the new broker"},
		{Key: "b", At: started.Add(2 * time.Minute), Role: "assistant", Content: "moved"},
	}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	m, err := bob.PostMessage(ctx, api.PostMessageRequest{SessionID: bobID, RoomID: room, Kind: api.KindNote, Body: "the broker moved"}, "")
	if err != nil {
		t.Fatal(err)
	}
	carol := client.New(ts.URL, "dev:carol")
	carolReg, err := carol.RegisterSession(ctx, api.RegisterSessionRequest{Harness: api.HarnessCodex, HarnessSessionID: "c-1", Repo: "secret/vault"})
	if err != nil {
		t.Fatal(err)
	}
	carolID := carolReg.Session.ID
	if err := carol.Do(ctx, "PUT", "/api/v1/sessions/"+carolID+"/turns/1", api.UploadTurnRequest{TurnSeq: 1, Entries: []api.TranscriptEntry{
		{Key: "a", At: started, Role: "user", Content: "rotate the broker password"},
	}}, nil, nil); err != nil {
		t.Fatal(err)
	}

	var msg api.Message
	if err := h.local.Do(ctx, "GET", "/v1/messages/"+m.ID, nil, &msg); err != nil || msg.Author.SessionID != bobID {
		t.Fatalf("message = %+v, %v", msg, err)
	}
	var sess api.Session
	if err := h.local.Do(ctx, "GET", "/v1/sessions/"+bobID, nil, &sess); err != nil || sess.Repo != "acme/api" || sess.Owner.Person != "bob" {
		t.Fatalf("session = %+v, %v", sess, err)
	}
	var turns []api.Turn
	if err := h.local.Do(ctx, "GET", "/v1/sessions/"+bobID+"/turns?limit=1&at="+url.QueryEscape(msg.CreatedAt.Format(time.RFC3339Nano)), nil, &turns); err != nil ||
		len(turns) != 1 || turns[0].Entries[0].Content != "move the queue to the new broker" {
		t.Fatalf("turns = %+v, %v", turns, err)
	}
	var hits []api.SearchHit
	if err := h.local.Do(ctx, "GET", "/v1/search?q=broker", nil, &hits); err != nil || len(hits) != 2 {
		t.Fatalf("hits = %+v, %v", hits, err)
	}
	for _, hit := range hits {
		if hit.SessionID != bobID {
			t.Fatalf("hit of another session: %+v", hit)
		}
	}
	notFound := func(path string) {
		t.Helper()
		var le *LocalError
		if err := h.local.Do(ctx, "GET", path, nil, &json.RawMessage{}); !errors.As(err, &le) || le.Status != http.StatusNotFound {
			t.Fatalf("GET %s: %v, want 404", path, err)
		}
	}
	notFound("/v1/sessions/" + bobID + "/summary")
	notFound("/v1/sessions/" + carolID)
	notFound("/v1/sessions/" + carolID + "/turns")
	notFound("/v1/sessions/" + carolID + "/summary")
}

// markerScanner quarantines every turn whose text holds QUARANTINE-ME.
type markerScanner struct{}

func (markerScanner) Scan(_ context.Context, text string) ([]scan.Finding, error) {
	if strings.Contains(text, "QUARANTINE-ME") {
		return []scan.Finding{{Rule: "marker"}}, nil
	}
	return nil, nil
}

// End to end for session memory against the real server: a transcript
// grows, Stop queues a redacted turn, it uploads after the hold window; the
// server's re-scan quarantines a turn, the owner releases it through the
// helper; deletions in the helper and on the server reach the other side.
func TestMemoryEndToEndWithRealServer(t *testing.T) {
	ts := realServer(t, func(d *server.Deps) { d.Scanner = markerScanner{} })
	dir, err := os.MkdirTemp("", "bcm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	paths := Paths{Socket: filepath.Join(dir, "agent.sock"), State: filepath.Join(dir, "state"), Config: filepath.Join(dir, "config")}
	if _, err := Enrol(context.Background(), EnrolOptions{Server: ts.URL, Name: "laptop", DevPerson: "alice:acme-devs", ConfigDir: paths.Config}); err != nil {
		t.Fatal(err)
	}
	th := startHelperAt(t, nil, paths, func(c *Config) { c.HoldWindow = 200 * time.Millisecond })
	h := &memHelper{testHelper: th, tr: &claudeTranscript{t: t, path: filepath.Join(dir, "m.jsonl")}}
	repo := gitRepo(t, "git@git.example.org:acme/api.git", "main")
	if err := h.local.Do(context.Background(), "POST", "/v1/sessions", api.HelperRegisterRequest{
		Harness: api.HarnessClaudeCode, HarnessSessionID: "m1", TranscriptPath: h.tr.path, Cwd: repo, PID: os.Getpid(),
	}, &h.reg); err != nil {
		t.Fatal(err)
	}
	sid := h.reg.Session.ID
	if sid == "" {
		t.Fatal("not registered")
	}
	eventually(t, "connected", func() bool {
		var st api.Status
		_ = h.local.Do(context.Background(), "GET", "/v1/status?harness_session_id=m1", nil, &st)
		return st.Connected
	})
	alice := client.New(ts.URL, "dev:alice:acme-devs")
	bob := client.New(ts.URL, "dev:bob:acme-devs")
	serverTurns := func(c *client.Client) []api.Turn {
		var turns []api.Turn
		if err := c.Do(context.Background(), "GET", "/api/v1/sessions/"+sid+"/turns", nil, &turns, nil); err != nil {
			t.Fatal(err)
		}
		return turns
	}

	token := fakeToken(t)
	h.tr.prompt("deploy the api")
	h.tr.toolResult("TOKEN=" + token)
	h.tr.reply("deployed")
	h.tr.end()
	h.stop(t)
	eventually(t, "the turn in the hold window", func() bool { return h.status(t).State == api.MemoryPending })
	eventually(t, "turn 1 on the server", func() bool { return len(serverTurns(bob)) == 1 })
	got := serverTurns(bob)[0]
	if got.TurnSeq != 1 || len(got.Entries) != 3 || strings.Contains(got.Entries[1].Content, token) || len(got.Redactions) == 0 {
		t.Fatalf("server turn = %+v", got)
	}
	eventually(t, "up to date", func() bool { return h.status(t).State == api.MemoryOK })

	// the server's second scan quarantines turn 2
	h.tr.prompt("note QUARANTINE-ME")
	h.tr.end()
	h.stop(t)
	eventually(t, "quarantined", func() bool {
		m := h.status(t)
		return m.State == api.MemoryQuarantined && len(m.QuarantinedTurns) == 1 && m.QuarantinedTurns[0] == 2
	})
	if n := len(serverTurns(bob)); n != 1 {
		t.Fatalf("bob sees %d turns while turn 2 is quarantined", n)
	}
	// the owner releases it from the pane
	h.do(t, "DELETE", "/v1/turns/m1/2/hold", nil)
	eventually(t, "released", func() bool { return h.status(t).State == api.MemoryOK && len(serverTurns(bob)) == 2 })

	// deleting in the helper deletes on the server
	h.do(t, "DELETE", "/v1/turns/m1/1", nil)
	if turns := serverTurns(alice); len(turns) != 1 || turns[0].TurnSeq != 2 {
		t.Fatalf("server turns after the helper's delete = %+v", turns)
	}
	// deleting on the server reaches the helper
	if err := alice.Do(context.Background(), "DELETE", "/api/v1/sessions/"+sid+"/turns/2", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the server's delete in the helper", func() bool { return len(h.turns(t)) == 0 })

	// a retried upload after an outage is a no-op for entries already there
	h.tr.prompt("turn 3")
	h.tr.end()
	h.stop(t)
	eventually(t, "turn 3", func() bool { return len(serverTurns(alice)) == 1 })
	if err := alice.Do(context.Background(), "DELETE", "/api/v1/sessions/"+sid+"/transcript", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the transcript delete in the helper", func() bool { return len(h.turns(t)) == 0 })
}
