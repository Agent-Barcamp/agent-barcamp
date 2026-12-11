package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
)

// The person's switches go into the workstation's settings without
// touching what a team's plugin wrote there, and switching back on removes
// them.
func TestLocalOptOutKeepsTheOtherSettings(t *testing.T) {
	dir := t.TempDir()
	writeSettings(t, dir, `{"server": "https://barcamp.example.org", "forge": "github"}`)
	off, on := false, true
	if err := SetLocalOptOut(dir, &off, &off); err != nil {
		t.Fatal(err)
	}
	if got := LocalOptOut(dir); !got.Off || !got.MemoryOff {
		t.Fatalf("opt-out = %+v", got)
	}
	var raw map[string]any
	data, _ := os.ReadFile(filepath.Join(dir, settingsFile))
	if err := json.Unmarshal(data, &raw); err != nil || raw["server"] != "https://barcamp.example.org" || raw["forge"] != "github" ||
		raw["enabled"] != false || raw["memory"] != "off" {
		t.Fatalf("settings = %s (%v)", data, err)
	}
	if s := DefaultServer(dir, func(string) string { return "" }); s != "https://barcamp.example.org" {
		t.Fatalf("the settings no longer load: server %q", s)
	}
	if err := SetLocalOptOut(dir, &on, nil); err != nil {
		t.Fatal(err)
	}
	if got := LocalOptOut(dir); got.Off || !got.MemoryOff {
		t.Fatalf("after on = %+v", got)
	}
	if err := SetLocalOptOut(dir, nil, &on); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(filepath.Join(dir, settingsFile))
	raw = nil
	_ = json.Unmarshal(data, &raw)
	if _, ok := raw["enabled"]; ok || raw["memory"] != nil || len(raw) != 2 {
		t.Fatalf("settings after both on = %s", data)
	}
	// a fresh workstation gets a settings file with only the switch
	fresh := filepath.Join(t.TempDir(), "new")
	if err := SetLocalOptOut(fresh, &off, nil); err != nil || !LocalOptOut(fresh).Off {
		t.Fatalf("fresh: %v %+v", err, LocalOptOut(fresh))
	}
}

// Either switch off wins: the workstation's or the account's.
func TestOptOutEitherOffWins(t *testing.T) {
	for _, tc := range []struct {
		local OptOut
		prefs Preferences
		want  OptOut
	}{
		{OptOut{}, Preferences{}, OptOut{}},
		{OptOut{}, Preferences{Memory: "on", Chat: "on"}, OptOut{}},
		{OptOut{MemoryOff: true}, Preferences{Memory: "on"}, OptOut{MemoryOff: true}},
		{OptOut{}, Preferences{Memory: "off"}, OptOut{MemoryOff: true}},
		{OptOut{}, Preferences{Chat: "off"}, OptOut{Off: true}},
		{OptOut{Off: true}, Preferences{Chat: "on"}, OptOut{Off: true}},
	} {
		if got := tc.local.With(tc.prefs); got != tc.want {
			t.Errorf("%+v with %+v = %+v, want %+v", tc.local, tc.prefs, got, tc.want)
		}
	}
}

// With memory off on the workstation every session starts private and the
// status says why; private off resumes that one session only.
func TestMemoryOffStartsSessionsPrivate(t *testing.T) {
	h := startHelper(t, fake.New(t), nil)
	off := false
	if err := SetLocalOptOut(h.paths.Config, nil, &off); err != nil {
		t.Fatal(err)
	}
	res := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "c-1", PID: os.Getpid()})
	if !res.Session.Private {
		t.Fatal("a session started with memory off is not private")
	}
	var st HelperStatus
	if err := h.local.Do(context.Background(), "GET", "/v1/status?harness_session_id=c-1", nil, &st); err != nil || !st.OptOut.MemoryOff || st.Memory.State != api.MemoryPrivate {
		t.Fatalf("status = %+v, %v", st, err)
	}
	if err := h.local.Do(context.Background(), "POST", "/v1/sessions/c-1/private", api.HelperPrivateRequest{Private: false}, nil); err != nil {
		t.Fatal(err)
	}
	if again := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "c-1", PID: os.Getpid()}); again.Session.Private {
		t.Fatal("private off did not resume the session")
	}
	if other := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "c-2", PID: os.Getpid()}); !other.Session.Private {
		t.Fatal("private off of one session resumed the next one too")
	}
}

// Switched off, the helper takes no session, and the sessions it has
// leave their rooms.
func TestSwitchedOffTakesNoSessions(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, nil)
	h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "c-1", PID: os.Getpid()})
	off := false
	if err := SetLocalOptOut(h.paths.Config, &off, nil); err != nil {
		t.Fatal(err)
	}
	// what `agent-barcamp off` does after writing the switch
	if err := h.local.Do(context.Background(), http.MethodPost, "/v1/preferences/refresh", nil, nil); err != nil {
		t.Fatal(err)
	}
	err := h.local.Do(context.Background(), http.MethodPost, "/v1/sessions", api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "c-2"}, nil)
	if status, code := enrolCode(err); status != 503 || code != "barcamp_off" {
		t.Fatalf("register while off = %v", err)
	}
	eventually(t, "the session ended", func() bool {
		var hs api.HelperSession
		return h.local.Do(context.Background(), "GET", "/v1/sessions/resolve?harness_session_id=c-1", nil, &hs) != nil
	})
	var st HelperStatus
	if err := h.local.Do(context.Background(), "GET", "/v1/status", nil, &st); err != nil || !st.OptOut.Off {
		t.Fatalf("status = %+v, %v", st, err)
	}
}

// The server refuses a turn with memory_off once the person switched memory
// off for their account: the turn is dropped here and the session is
// private from then on.
func TestMemoryOffOnTheServerMakesTheSessionPrivate(t *testing.T) {
	h := startHelper(t, fake.New(t), nil)
	res := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "c-1", PID: os.Getpid()})
	a := h.agent
	a.mu.Lock()
	ms := &memSession{HSID: "c-1", Harness: api.HarnessCodex, ServerID: res.Session.ID, Turns: []*memTurn{{Seq: 1, State: api.TurnUploading, ServerID: res.Session.ID}}}
	a.mem.sessions["c-1"] = ms
	a.mu.Unlock()
	a.finishUpload(context.Background(), nil, uploadJob{hsid: "c-1", serverID: res.Session.ID, seq: 1}, &client.Error{Status: 409, Code: "memory_off"})
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(ms.Turns) != 0 || !a.st.Sessions["c-1"].Private {
		t.Fatalf("turns %d, private %v", len(ms.Turns), a.st.Sessions["c-1"].Private)
	}
}

// agent-barcamp off|on|private always|default flips the workstation's switch,
// the account's preference when enrolled, and tells a running helper.
func TestSwitchFlipsWorkstationAccountAndHelper(t *testing.T) {
	var puts []Preferences
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p Preferences
		if r.Method != http.MethodPut || r.URL.Path != "/api/v1/me/preferences" || json.NewDecoder(r.Body).Decode(&p) != nil {
			http.Error(w, "{}", http.StatusNotFound)
			return
		}
		puts = append(puts, p)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	h := startHelper(t, fake.New(t), nil)
	if _, err := SaveCredential(h.paths.Config, Credential{Server: srv.URL, Name: "laptop", Credential: "c"}); err != nil {
		t.Fatal(err)
	}
	writeSettings(t, h.paths.Config, `{"server": "`+srv.URL+`"}`)
	var out strings.Builder
	o := SwitchOptions{Paths: h.paths, Out: &out, Getenv: func(string) string { return "" }}
	if err := Switch(context.Background(), SwitchMemoryAlways, o); err != nil {
		t.Fatal(err)
	}
	if !LocalOptOut(h.paths.Config).MemoryOff || len(puts) != 1 || puts[0] != (Preferences{Memory: "off"}) || !strings.Contains(out.String(), "and for your account") {
		t.Fatalf("private always: %+v %+v %q", LocalOptOut(h.paths.Config), puts, out.String())
	}
	if err := Switch(context.Background(), SwitchOff, o); err != nil {
		t.Fatal(err)
	}
	var st HelperStatus
	if err := h.local.Do(context.Background(), "GET", "/v1/status", nil, &st); err != nil || !st.OptOut.Off || !st.OptOut.MemoryOff {
		t.Fatalf("helper status = %+v, %v", st.OptOut, err)
	}
	for _, which := range []string{SwitchOn, SwitchMemoryDefault} {
		if err := Switch(context.Background(), which, o); err != nil {
			t.Fatal(err)
		}
	}
	if got := LocalOptOut(h.paths.Config); got != (OptOut{}) || len(puts) != 4 || puts[2] != (Preferences{Chat: "on"}) {
		t.Fatalf("after on and default: %+v %+v", got, puts)
	}
}
