package agent

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
)

// raw sends a request to the helper's socket as any client may, and returns
// the status and the body.
func (h *testHelper) raw(t *testing.T, method, path, body string) (int, string) {
	t.Helper()
	c := http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", h.paths.Socket)
	}}}
	defer c.CloseIdleConnections()
	req, err := http.NewRequestWithContext(context.Background(), method, "http://agent-barcamp"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(data)
}

// A session whose plugin is older than 0.18.0 keeps running after an update
// and still asks for rooms: the helper tells its agent to restart it.
func TestRoomRoutesAskForARestart(t *testing.T) {
	h := startHelper(t, fake.New(t), nil)
	reg := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "a1"})
	for _, r := range []struct{ method, path, body string }{
		{"POST", "/v1/rooms/join", `{"session_id":"` + reg.Session.ID + `","kind":"repo","key":"acme/web"}`},
		{"POST", "/v1/rooms/r1/leave", `{"session_id":"` + reg.Session.ID + `"}`},
		{"GET", "/v1/rooms?scope=all", ""},
		{"GET", "/v1/rooms/r1/messages?limit=50&thread=m1", ""},
		{"GET", "/v1/rooms/r1/presence", ""},
	} {
		status, body := h.raw(t, r.method, r.path, r.body)
		if status != http.StatusGone || !strings.Contains(body, `"code":"restart_session"`) ||
			!strings.Contains(body, "Agent Barcamp was updated") || !strings.Contains(body, "restart this session") {
			t.Errorf("%s %s = %d %s", r.method, r.path, status, body)
		}
	}
}

func TestStatusAndRegistrationNameNoRooms(t *testing.T) {
	h := startHelper(t, fake.New(t), nil)
	h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "a1"})
	if _, body := h.raw(t, "GET", "/v1/status?harness_session_id=a1", ""); strings.Contains(body, `"rooms"`) {
		t.Errorf("status = %s", body)
	}
}

// The state of a helper before 0.18.0 lists each session's rooms: it loads,
// and the sessions survive.
func TestStateWithRoomsOfAnOlderHelperLoads(t *testing.T) {
	dir := t.TempDir()
	old := `{"cursor":7,"sessions":{"a1":{"harness":"codex","harness_session_id":"a1","server_id":"sess-1","cwd":"/src","repo":"acme/web","touched":["acme/web"],"auto_join":[{"kind":"repo","key":"acme/web"}],` +
		`"state":"idle","private":false,"rooms":[{"id":"r1","kind":"repo","key":"acme/web","online":2},{"id":"r2","kind":"general","key":"general","online":1}],` +
		`"started_at":"2026-12-01T10:00:00Z","last_hook":"2026-12-01T10:05:00Z"}},"queue":[],"journal":{}}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := New(Config{Paths: Paths{State: dir, Config: dir}})
	if err != nil {
		t.Fatal(err)
	}
	a.loadState()
	s := a.st.Sessions["a1"]
	if a.st.Cursor != 7 || s == nil || s.ServerID != "sess-1" || s.Repo != "acme/web" {
		t.Fatalf("cursor %d, session %+v", a.st.Cursor, s)
	}
}

// rooms in config.json and in the server's session configuration are left
// over from before 0.18.0: whatever they hold, the rest applies.
func TestRoomsInConfigurationAreNotChecked(t *testing.T) {
	for _, rooms := range []string{`{"rules":[{"kind":"general","attribute":"Not A Name"}]}`, `"whatever"`} {
		dir := t.TempDir()
		data := `{"forge":"gitlab","rooms":` + rooms + `}`
		if err := os.WriteFile(filepath.Join(dir, settingsFile), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if s, err := loadSettings(dir); err != nil || s.Forge != forgeGitLab {
			t.Errorf("rooms %s: forge %q, err %v", rooms, s.Forge, err)
		}
	}
	off := api.SessionConfig{Rooms: json.RawMessage(`{"rules":[{"kind":"general"}]}`)}
	if err := acceptServerConfig(off); err != nil {
		t.Errorf("server configuration: %v", err)
	}
}
