package agent

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
)

// oidcServer is a fake server that signs people in through a fake OIDC
// provider, as a real deployment does.
func oidcServer(t *testing.T) *fake.Server {
	t.Helper()
	issuer := fakeIssuer(t, "at-alice")
	srv := fake.New(t)
	srv.SetConfig(api.ServerConfig{OIDCIssuer: issuer.URL, OIDCClientID: "barcamp-cli", OIDCScopes: []string{"openid"}})
	srv.AddOIDCToken("at-alice", "alice")
	return srv
}

// browserQueue is a browser that waits for the test to sign in: each page
// the helper opens is queued, and signIn follows it to the loopback
// callback.
type browserQueue chan string

func (b browserQueue) open(u string) error { b <- u; return nil }

func (b browserQueue) signIn(t *testing.T) {
	t.Helper()
	select {
	case u := <-b:
		resp, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	case <-time.After(10 * time.Second):
		t.Fatal("the helper opened no sign-in page")
	}
}

func enrolStatus(t *testing.T, h *testHelper) api.EnrolStatus {
	t.Helper()
	var st api.EnrolStatus
	if err := h.local.Do(context.Background(), http.MethodGet, "/v1/enrol", nil, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func enrolCode(err error) (int, string) {
	var le *LocalError
	if errors.As(err, &le) {
		return le.Status, le.Body.Code
	}
	return 0, ""
}

func TestHelperEnrolsFromASession(t *testing.T) {
	srv := oidcServer(t)
	browser := make(browserQueue, 4)
	h := startHelper(t, nil, func(c *Config) { c.OpenBrowser = browser.open })
	ctx := context.Background()
	req := api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "c-1"}

	err := h.local.Do(ctx, http.MethodPost, "/v1/sessions", req, nil)
	if status, code := enrolCode(err); status != 503 || code != "not_enrolled" {
		t.Fatalf("register before enrolment = %v", err)
	}
	if st := enrolStatus(t, h); st.State != api.EnrolNone {
		t.Fatalf("enrolment before = %+v", st)
	}
	var status api.Status
	if err := h.local.Do(ctx, http.MethodGet, "/v1/status", nil, &status); err != nil || status.Enrolment.State != api.EnrolNone {
		t.Fatalf("status before = %+v, %v", status, err)
	}

	var started api.EnrolStatus
	if err := h.local.Do(ctx, http.MethodPost, "/v1/enrol", api.HelperEnrolRequest{Server: srv.URL + "/"}, &started); err != nil {
		t.Fatal(err)
	}
	if started.State != api.EnrolRunning || started.Server != srv.URL || !strings.Contains(started.SignInURL, "/authorize?") {
		t.Fatalf("started = %+v", started)
	}
	// a second request while the browser waits
	err = h.local.Do(ctx, http.MethodPost, "/v1/enrol", api.HelperEnrolRequest{Server: srv.URL}, nil)
	if status, code := enrolCode(err); status != 409 || code != "enrolling" {
		t.Fatalf("second enrol = %v", err)
	}
	// a session that starts during the sign-in is kept for afterwards
	var kept api.RegisterSessionResponse
	if err := h.local.Do(ctx, http.MethodPost, "/v1/sessions", req, &kept); err != nil {
		t.Fatalf("register while enrolling = %v", err)
	}
	if err := h.local.Do(ctx, http.MethodGet, "/v1/status", nil, &status); err != nil || status.Enrolment.State != api.EnrolRunning {
		t.Fatalf("status while enrolling = %+v, %v", status, err)
	}

	browser.signIn(t)
	eventually(t, "the enrolment", func() bool { return enrolStatus(t, h).State == api.EnrolDone })
	cred, err := LoadCredential(h.paths.Config, "")
	host, _ := os.Hostname()
	if err != nil || cred.Server != srv.URL || cred.Name != shortHostname(host) {
		t.Fatalf("credential = %+v, %v", cred, err)
	}
	// the helper serves the new server without a restart
	eventually(t, "the kept session's registration", func() bool { return len(srv.Sessions()) == 1 })
	eventually(t, "the event stream", func() bool {
		var s api.Status
		return h.local.Do(ctx, http.MethodGet, "/v1/status?harness_session_id=c-1", nil, &s) == nil &&
			s.Connected && s.SessionID != "" && s.Enrolment.State == api.EnrolDone && s.Server == srv.URL
	})

	// enrolling again with the same server changes nothing
	var again api.EnrolStatus
	if err := h.local.Do(ctx, http.MethodPost, "/v1/enrol", api.HelperEnrolRequest{Server: srv.URL}, &again); err != nil || again.State != api.EnrolDone {
		t.Fatalf("enrol again = %+v, %v", again, err)
	}
}

func TestHelperEnrolRefusals(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, func(c *Config) { c.OpenBrowser = func(string) error { return nil } })
	ctx := context.Background()
	for _, server := range []string{"barcamp.example.org", "ftp://barcamp.example.org", "http://barcamp.example.org", "https://"} {
		err := h.local.Do(ctx, http.MethodPost, "/v1/enrol", api.HelperEnrolRequest{Server: server}, nil)
		if status, code := enrolCode(err); status != 400 || code != "bad_request" {
			t.Errorf("enrol %q = %v, want 400 bad_request", server, err)
		}
	}
	err := h.local.Do(ctx, http.MethodPost, "/v1/enrol", api.HelperEnrolRequest{Server: "https://barcamp.example.org"}, nil)
	if status, code := enrolCode(err); status != 409 || code != "enrolled_elsewhere" || !strings.Contains(err.Error(), srv.URL) {
		t.Fatalf("enrol with another server = %v", err)
	}
	if st := enrolStatus(t, h); st.State != api.EnrolDone || st.Server != srv.URL {
		t.Fatalf("enrolment = %+v", st)
	}
}

// A sign-in that names no server uses the configured one, or the one the
// workstation is enrolled with; without either it says how to name one.
// `/barcamp enrol` without a URL only printed its usage.
func TestHelperEnrolWithoutAServerURL(t *testing.T) {
	ctx := context.Background()
	t.Setenv("AGENT_BARCAMP_SERVER", "")

	enrolled := fake.New(t)
	h := startHelper(t, enrolled, func(c *Config) { c.OpenBrowser = func(string) error { return nil } })
	var st api.EnrolStatus
	if err := h.local.Do(ctx, http.MethodPost, "/v1/enrol", api.HelperEnrolRequest{}, &st); err != nil || st.State != api.EnrolDone || st.Server != enrolled.URL {
		t.Fatalf("enrolled workstation = %+v, %v", st, err)
	}

	none := startHelper(t, nil, func(c *Config) { c.OpenBrowser = func(string) error { return nil } })
	err := none.local.Do(ctx, http.MethodPost, "/v1/enrol", api.HelperEnrolRequest{}, nil)
	if status, code := enrolCode(err); status != 400 || code != "no_server" || !strings.Contains(err.Error(), "server URL") {
		t.Fatalf("nothing configured = %v", err)
	}

	srv := oidcServer(t)
	browser := make(browserQueue, 1)
	configured := startHelper(t, nil, func(c *Config) { c.OpenBrowser = browser.open })
	if err := os.MkdirAll(configured.paths.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSettings(t, configured.paths.Config, `{"server": "`+srv.URL+`"}`)
	if err := configured.local.Do(ctx, http.MethodPost, "/v1/enrol", api.HelperEnrolRequest{}, &st); err != nil || st.Server != srv.URL {
		t.Fatalf("configured server = %+v, %v", st, err)
	}
	browser.signIn(t)
	eventually(t, "the enrolment", func() bool { return enrolStatus(t, configured).State == api.EnrolDone })
}

func TestHelperEnrolReplacesAnotherServer(t *testing.T) {
	old := fake.New(t)
	srv := oidcServer(t)
	browser := make(browserQueue, 1)
	h := startHelper(t, old, func(c *Config) { c.OpenBrowser = browser.open })
	ctx := context.Background()
	if err := h.local.Do(ctx, http.MethodPost, "/v1/enrol", api.HelperEnrolRequest{Server: srv.URL, Name: "box", Replace: true}, nil); err != nil {
		t.Fatal(err)
	}
	browser.signIn(t)
	eventually(t, "the enrolment", func() bool { return enrolStatus(t, h).State == api.EnrolDone })
	cred, err := LoadCredential(h.paths.Config, "")
	if err != nil || cred.Server != srv.URL || cred.Name != "box" {
		t.Fatalf("credential = %+v, %v", cred, err)
	}
	if st := enrolStatus(t, h); st.Server != srv.URL {
		t.Fatalf("enrolment = %+v", st)
	}
}

func TestHelperEnrolFailureIsReported(t *testing.T) {
	// nothing listens on the server URL, so reading its sign-in configuration fails
	h := startHelper(t, nil, func(c *Config) { c.OpenBrowser = func(string) error { return nil } })
	ctx := context.Background()
	err := h.local.Do(ctx, http.MethodPost, "/v1/enrol", api.HelperEnrolRequest{Server: "http://127.0.0.1:1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the failure", func() bool { return enrolStatus(t, h).State == api.EnrolFailed })
	if st := enrolStatus(t, h); !strings.Contains(st.Error, "sign-in configuration") || st.Server != "http://127.0.0.1:1" {
		t.Fatalf("enrolment = %+v", st)
	}
	var status api.Status
	if err := h.local.Do(ctx, http.MethodGet, "/v1/status", nil, &status); err != nil || status.Enrolment.State != api.EnrolFailed {
		t.Fatalf("status = %+v, %v", status, err)
	}
}

func TestDefaultServer(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	if got := DefaultServer(dir, getenv); got != "" {
		t.Fatalf("nothing configured = %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"server": "https://from-file.example.org"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := DefaultServer(dir, getenv); got != "https://from-file.example.org" {
		t.Fatalf("config file = %q", got)
	}
	env["AGENT_BARCAMP_SERVER"] = "https://from-env.example.org"
	if got := DefaultServer(dir, getenv); got != "https://from-env.example.org" {
		t.Fatalf("environment over config file = %q", got)
	}
	// the configuration file is no credential
	if _, err := LoadCredential(dir, ""); err != errNotEnrolled {
		t.Fatalf("LoadCredential with only config.json = %v", err)
	}
}

func TestHelperUsesConfiguredServer(t *testing.T) {
	a, b := fake.New(t), fake.New(t)
	dir := t.TempDir()
	for _, srv := range []*fake.Server{a, b} {
		if _, err := SaveCredential(dir, Credential{Server: srv.URL, Name: "laptop", Credential: srv.Enrol("alice", "laptop")}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"server": "`+b.URL+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_BARCAMP_SERVER", "")
	h, err := New(Config{Paths: Paths{Config: dir, State: t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	if c := h.serverClient(); c == nil || c.BaseURL != b.URL {
		t.Fatalf("server client = %+v, want %s", c, b.URL)
	}
}
