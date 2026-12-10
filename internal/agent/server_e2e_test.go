package agent

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client"
	"github.com/Agent-Barcamp/agent-barcamp/internal/fanout"
	"github.com/Agent-Barcamp/agent-barcamp/internal/providers"
	"github.com/Agent-Barcamp/agent-barcamp/internal/server"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
	"github.com/Agent-Barcamp/agent-barcamp/internal/testdb"
)

// realServer starts the real server on a fresh test database, with dev
// auth and every acme/** repository readable by the group acme-devs.
func realServer(t *testing.T) *httptest.Server {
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
	}, server.Deps{Store: st, Fanout: fan, Access: access, Tasks: tasks, Log: log})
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
	for _, args := range [][]string{{"init", "-q", "-b", branch}, {"remote", "add", "origin", remote}} {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(cmd.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return dir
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
	if reg.Session.Repo != "acme/api" || reg.Session.Ticket != "PROJ-12" || !strings.Contains(strings.Join(kinds, ","), "repo acme/api") {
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
	if c := inbox.contents()[0]; !strings.Contains(c, "codex session") || !strings.Contains(c, "Who changed the login flow?") {
		t.Fatalf("framed = %q", c)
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
