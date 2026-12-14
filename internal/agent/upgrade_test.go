package agent

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
)

// fakeOldHelper serves `<socket> <lock>` as a helper of a release before
// versioned helpers: GET /v1/status without a version and no shutdown
// route, holding the lock like a helper. It stops only on a signal.
func fakeOldHelper(args []string) int {
	if len(args) != 2 {
		return 2
	}
	lock, err := acquireLock(args[1])
	if err != nil {
		return 1
	}
	defer lock.Close()
	l, err := net.Listen("unix", args[0])
	if err != nil {
		return 1
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"connected": true})
	})
	_ = http.Serve(l, mux)
	return 0
}

// inProcessStart starts helpers of version in this process, as
// EnsureRunning starts `agent-barcamp agent`.
func inProcessStart(t *testing.T, paths Paths, version string, srv *fake.Server) (start func() (<-chan struct{}, error), started func() int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var mu sync.Mutex
	var exits []chan struct{}
	t.Cleanup(func() {
		cancel()
		mu.Lock()
		defer mu.Unlock()
		for _, e := range exits {
			select {
			case <-e:
			case <-time.After(5 * time.Second):
			}
		}
	})
	start = func() (<-chan struct{}, error) {
		cfg := testConfig(paths)
		cfg.Version = version
		a, err := New(cfg)
		if err != nil {
			return nil, err
		}
		exited := make(chan struct{})
		mu.Lock()
		exits = append(exits, exited)
		mu.Unlock()
		go func() { defer close(exited); _ = a.Run(ctx) }()
		return exited, nil
	}
	return start, func() int { mu.Lock(); defer mu.Unlock(); return len(exits) }
}

func helperVersion(t *testing.T, l *Local) string {
	t.Helper()
	var st HelperStatus
	if err := l.Do(context.Background(), http.MethodGet, "/v1/status", nil, &st); err != nil {
		t.Fatal(err)
	}
	return st.Version
}

func TestOlderVersion(t *testing.T) {
	for _, c := range []struct {
		running, own string
		older        bool
	}{
		{"0.3.0", "0.9.0", true},
		{"", "0.9.0", true},
		{"dev", "0.9.0", true},
		{"0.9.0", "0.9.0", false},
		{"v0.9.0", "0.9.0", false},
		{"0.10.0", "0.9.0", false},
		{"0.9.0", "0.10.0", true},
		{"1.0.0", "0.9.0", false},
		{"0.9.0-rc.1", "0.9.0", true},
		{"0.9.0", "0.9.0-rc.1", false},
		{"0.9.1", "v0.9.2", true},
		// a build without a release version never replaces a helper
		{"0.3.0", "dev", false},
		{"", "", false},
	} {
		if got := olderVersion(c.running, c.own); got != c.older {
			t.Errorf("olderVersion(%q, %q) = %v, want %v", c.running, c.own, got, c.older)
		}
	}
}

func TestStatusReportsVersion(t *testing.T) {
	h := startHelper(t, nil, func(c *Config) { c.Version = "0.9.0" })
	if v := helperVersion(t, h.local); v != "0.9.0" {
		t.Fatalf("status version %q", v)
	}
}

// A session of a newer release replaces an older helper: the old one hands
// over through POST /v1/shutdown, the new one keeps its sessions and
// delivers its queue once.
func TestEnsureRunningReplacesOlderHelper(t *testing.T) {
	srv := fake.New(t)
	old := startHelper(t, srv, func(c *Config) { c.Version = "0.3.0" })
	transcript := filepath.Join(old.dir, "u1.jsonl")
	inboxPath := filepath.Join(old.dir, "inbox.sock")
	reg := old.register(t, api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "u1", TranscriptPath: transcript, InboxSocket: inboxPath, PID: os.Getpid()})
	bob := srv.AddSession("bob", api.HarnessClaudeCode, "")
	eventually(t, "the event stream", func() bool { return srv.Connects() > 0 })
	// the session's inbox is not there yet, so the message stays queued
	m := srv.Post(bob.Owner, api.PostMessageRequest{ToSessionID: reg.Session.ID, Kind: api.KindQuestion, Body: "q"})
	eventually(t, "the message queued", func() bool {
		old.agent.mu.Lock()
		defer old.agent.mu.Unlock()
		for _, it := range old.agent.st.Queue {
			if it.MessageID == m.ID {
				return true
			}
		}
		return false
	})

	start, started := inProcessStart(t, old.paths, "0.9.0", srv)
	l, err := ensureRunning(context.Background(), old.paths, ensureOptions{version: "0.9.0", wait: 5 * time.Second, start: start})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-old.done:
		if err != nil {
			t.Fatal(err)
		}
		old.done <- nil
	case <-time.After(5 * time.Second):
		t.Fatal("the old helper still runs")
	}
	if v := helperVersion(t, l); v != "0.9.0" {
		t.Fatalf("serving version %q", v)
	}
	if started() == 0 {
		t.Fatal("no new helper started")
	}
	var st HelperStatus
	if err := l.Do(context.Background(), http.MethodGet, "/v1/status?harness_session_id=u1", nil, &st); err != nil {
		t.Fatal(err)
	}
	if st.SessionID != reg.Session.ID {
		t.Fatalf("the new helper lost the session: %+v", st.Status)
	}
	if s, _ := srv.Session(reg.Session.ID); s.State == api.StateEnded {
		t.Fatal("the handover ended the session on the server")
	}

	inbox := newFakeInbox(t, old.dir, transcript)
	eventually(t, "delivery by the new helper", func() bool { return acked(srv, m.ID, reg.Session.ID) == 1 })
	time.Sleep(100 * time.Millisecond)
	if n := inbox.count(MessageMarker(m.ID)); n != 1 {
		t.Fatalf("delivered %d times across the handover", n)
	}
}

// Sessions that start together replace the older helper with one helper:
// the lock lets one of their helpers serve and the others exit.
func TestEnsureRunningConcurrentReplace(t *testing.T) {
	old := startHelper(t, nil, func(c *Config) { c.Version = "0.3.0" })
	var mu sync.Mutex
	var serving int
	start, _ := inProcessStart(t, old.paths, "0.9.0", nil)
	countingStart := func() (<-chan struct{}, error) {
		exited, err := start()
		if err != nil {
			return nil, err
		}
		out := make(chan struct{})
		mu.Lock()
		serving++
		mu.Unlock()
		go func() {
			<-exited
			mu.Lock()
			serving--
			mu.Unlock()
			close(out)
		}()
		return out, nil
	}
	var wg sync.WaitGroup
	versions := make([]string, 4)
	for i := range versions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, err := ensureRunning(context.Background(), old.paths, ensureOptions{version: "0.9.0", wait: 5 * time.Second, start: countingStart})
			if err != nil {
				t.Error(err)
				return
			}
			var st HelperStatus
			if err := l.Do(context.Background(), http.MethodGet, "/v1/status", nil, &st); err != nil {
				t.Error(err)
			}
			versions[i] = st.Version
		}()
	}
	wg.Wait()
	for _, v := range versions {
		if v != "0.9.0" {
			t.Fatalf("versions %v", versions)
		}
	}
	eventually(t, "one helper left", func() bool { mu.Lock(); defer mu.Unlock(); return serving == 1 })
}

// An older session never replaces a newer helper, and the helper refuses
// to shut down for it.
func TestEnsureRunningKeepsNewerHelper(t *testing.T) {
	h := startHelper(t, nil, func(c *Config) { c.Version = "1.0.0" })
	start := func() (<-chan struct{}, error) {
		t.Error("started a helper while a newer one runs")
		return nil, errors.New("no")
	}
	l, err := ensureRunning(context.Background(), h.paths, ensureOptions{version: "0.9.0", wait: time.Second, start: start})
	if err != nil {
		t.Fatal(err)
	}
	if v := helperVersion(t, l); v != "1.0.0" {
		t.Fatalf("serving version %q", v)
	}
	err = h.local.Do(context.Background(), http.MethodPost, "/v1/shutdown", api.HelperShutdownRequest{Version: "0.9.0"}, nil)
	var le *LocalError
	if !errors.As(err, &le) || le.Status != http.StatusConflict {
		t.Fatalf("shutdown for an older version = %v", err)
	}
	if !h.local.Alive(context.Background()) {
		t.Fatal("the newer helper stopped")
	}
}

// A helper of a release without the shutdown route gets SIGTERM, since its
// process is an agent-barcamp binary.
func TestEnsureRunningSignalsHelperWithoutShutdownRoute(t *testing.T) {
	dir, err := os.MkdirTemp("", "bc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	paths := Paths{Socket: filepath.Join(dir, "agent.sock"), State: filepath.Join(dir, "state"), Config: filepath.Join(dir, "config")}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "agent-barcamp")
	if err := os.Symlink(exe, bin); err != nil {
		t.Fatal(err)
	}
	oldHelper := exec.Command(bin, paths.Socket, filepath.Join(paths.State, "agent.lock"))
	if err := oldHelper.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- oldHelper.Wait() }()
	t.Cleanup(func() { _ = oldHelper.Process.Kill() })
	eventually(t, "the old helper", func() bool { return Dial(paths.Socket).Alive(context.Background()) })

	start, _ := inProcessStart(t, paths, "0.9.0", nil)
	l, err := ensureRunning(context.Background(), paths, ensureOptions{version: "0.9.0", wait: 5 * time.Second, start: start})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.Sys().(syscall.WaitStatus).Signal() != syscall.SIGTERM {
			t.Fatalf("the old helper ended with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the old helper still runs")
	}
	if v := helperVersion(t, l); v != "0.9.0" {
		t.Fatalf("serving version %q", v)
	}
}

// Whatever answers on the socket is never signalled unless it is an
// agent-barcamp binary: here it is this test process, which keeps
// serving, and the caller gets the old helper rather than none.
func TestEnsureRunningSignalsNoOtherProcess(t *testing.T) {
	dir, err := os.MkdirTemp("", "bc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	paths := Paths{Socket: filepath.Join(dir, "agent.sock"), State: filepath.Join(dir, "state"), Config: filepath.Join(dir, "config")}
	ln, err := net.Listen("unix", paths.Socket)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]any{}) })
	go func() { _ = http.Serve(ln, mux) }()
	t.Cleanup(func() { ln.Close() })
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM)
	t.Cleanup(func() { signal.Stop(signals) })
	start := func() (<-chan struct{}, error) {
		exited := make(chan struct{})
		close(exited) // as a helper that finds the lock taken
		return exited, nil
	}
	l, err := ensureRunning(context.Background(), paths, ensureOptions{version: "0.9.0", wait: 300 * time.Millisecond, handover: 300 * time.Millisecond, start: start})
	if err != nil {
		t.Fatal(err)
	}
	if !l.Alive(context.Background()) {
		t.Fatal("the old helper is gone")
	}
	select {
	case s := <-signals:
		t.Fatalf("signalled %v", s)
	default:
	}
}
