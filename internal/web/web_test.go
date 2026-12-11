package web_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/fanout"
	"github.com/Agent-Barcamp/agent-barcamp/internal/oidctest"
	"github.com/Agent-Barcamp/agent-barcamp/internal/providers"
	"github.com/Agent-Barcamp/agent-barcamp/internal/scan"
	"github.com/Agent-Barcamp/agent-barcamp/internal/server"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
	"github.com/Agent-Barcamp/agent-barcamp/internal/testdb"
	"github.com/Agent-Barcamp/agent-barcamp/internal/web"
)

// app is the server with its web UI behind TLS, a fake identity provider
// and a real database.
type app struct {
	t    *testing.T
	url  string
	ts   *httptest.Server
	idp  *oidctest.Provider
	srv  *server.Server
	st   *store.Store
	pool *pgxpool.Pool
}

type options struct {
	group     string
	freshness auth.Freshness
	refresh   bool
	// api wraps the API handler the pages call, to stand in for parts of
	// the API contract the server does not answer yet.
	api func(http.Handler) http.Handler
}

func newApp(t *testing.T, o options) *app {
	t.Helper()
	ctx := context.Background()
	pool, err := store.Connect(ctx, testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	log := slog.New(slog.DiscardHandler)
	fan := fanout.NewPostgres(pool, log)
	st := store.New(pool, fan)
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsurePartitions(ctx, time.Now(), 2); err != nil {
		t.Fatal(err)
	}
	access, err := providers.NewStatic(providers.StaticConfig{Rules: []providers.StaticRule{
		{Groups: []string{"acme-devs"}, Repos: []string{"acme/**"}},
		{People: []string{"carol"}, Repos: []string{"secret/**"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	tasks, _ := providers.NewPattern(providers.DefaultKeyPattern)

	idp := oidctest.New(t)
	idp.AddClient("barcamp-web", "s3cret")
	sealer, err := auth.NewSealer(bytes.Repeat([]byte{7}, auth.SealerKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(nil)
	base := "https://" + ts.Listener.Addr().String()
	client := auth.NewClient(auth.ClientConfig{
		Issuer: idp.URL, ClientID: "barcamp-web", ClientSecret: "s3cret",
		RedirectURL: base + "/auth/callback", Scopes: []string{"openid", "profile", "offline_access"},
	})
	cfg := server.Config{
		DevAuth: true, AdminsGroup: "admins", OperatorsGroup: "ops", GeneralRoom: "general", RoomLimit: 10,
		TaskIdleClose: 14 * 24 * time.Hour, TaskRetention: 30 * 24 * time.Hour, RepoRetention: 90 * 24 * time.Hour,
		DirectRetention: 30 * 24 * time.Hour, TombstoneRetention: 365 * 24 * time.Hour, MaintenanceInterval: time.Hour,
		TurnRetention: 90 * 24 * time.Hour, SummaryRetention: 365 * 24 * time.Hour, AccessLogRetention: 365 * 24 * time.Hour,
		MaxTurnSize: 8 << 20, S3Threshold: 64 << 10,
	}
	// A scanner makes uploads wait for a re-scan, which tests finish through
	// the store; its loop never runs here.
	deps := server.Deps{Store: st, Access: access, Tasks: tasks, Sealer: sealer, Scanner: idleScanner{}, Log: log}
	if o.refresh {
		cfg.Web.GroupsRefreshInterval = time.Hour
		cfg.Web.GroupsGrace = time.Hour
		deps.WebTokens = client
	}
	srv := server.New(cfg, deps)
	// The fan-out wakes the pages' live updates; it must stop before the
	// pool closes.
	fanCtx, stopFan := context.WithCancel(ctx)
	fanDone := make(chan struct{})
	go func() { _ = fan.Run(fanCtx); close(fanDone) }()
	t.Cleanup(func() { stopFan(); <-fanDone })
	var apiHandler http.Handler = srv.Handler()
	if o.api != nil {
		apiHandler = o.api(apiHandler)
	}
	ui, err := web.New(web.Config{
		Client: client, Sealer: sealer, Store: st, API: apiHandler, SessionTTL: time.Hour, Signals: fan, EventPoll: time.Second,
		Freshness: o.freshness, Group: o.group, AdminsGroup: "admins",
		Retention: []web.Retention{{Item: "Messages in repo rooms", Kept: "90 days"}}, Log: log,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = ui.Handler()
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return &app{t: t, url: base, ts: ts, idp: idp, srv: srv, st: st, pool: pool}
}

// idleScanner is never called: no scan loop runs in these tests.
type idleScanner struct{}

func (idleScanner) Scan(context.Context, string) ([]scan.Finding, error) { return nil, nil }

// browser is one person's browser with its cookies.
type browser struct {
	t      *testing.T
	a      *app
	follow *http.Client
	stay   *http.Client
}

func (a *app) browser() *browser {
	jar, _ := cookiejar.New(nil)
	// ts.Client is shared; each browser needs its own client and jar.
	follow := &http.Client{Transport: a.ts.Client().Transport, Jar: jar}
	stay := &http.Client{Transport: follow.Transport, Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &browser{t: a.t, a: a, follow: follow, stay: stay}
}

// login signs a person in through the identity provider.
func (a *app) login(person string, groups ...string) *browser {
	a.t.Helper()
	a.idp.SetUser(person, oidctest.User{Name: strings.ToUpper(person[:1]) + person[1:], Groups: groups})
	a.idp.SignInAs(person)
	b := a.browser()
	status, body, final := b.get("/rooms")
	if status != http.StatusOK || final != "/rooms" {
		a.t.Fatalf("login %s: %d at %s: %s", person, status, final, body)
	}
	return b
}

func (b *browser) get(path string, header ...string) (int, string, string) {
	b.t.Helper()
	req, _ := http.NewRequest("GET", b.a.url+path, nil)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := b.follow.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), resp.Request.URL.Path
}

// post submits a form without following the redirect and returns the
// status, the Location and the body.
func (b *browser) post(path string, form url.Values, header ...string) (int, string, string) {
	b.t.Helper()
	req, _ := http.NewRequest("POST", b.a.url+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := b.stay.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Location"), string(body)
}

var csrfPattern = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

// csrf reads the CSRF token from a page.
func (b *browser) csrf() string {
	b.t.Helper()
	_, body, _ := b.get("/me")
	m := csrfPattern.FindStringSubmatch(body)
	if m == nil {
		b.t.Fatalf("no CSRF token on /me: %s", body)
	}
	return m[1]
}

// apiAs calls the API with a development token.
func (a *app) apiAs(token, method, path string, body, out any) int {
	a.t.Helper()
	var rd io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		rd = bytes.NewReader(data)
	}
	req, _ := http.NewRequest(method, a.url+path, rd)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := a.ts.Client().Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if out != nil && resp.StatusCode < 300 {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			a.t.Fatal(err)
		}
	}
	return resp.StatusCode
}

// repoRoom registers a session of the person in a repository and returns
// the session and the repository's room.
func (a *app) repoRoom(devToken, harnessID, repo string) (api.Session, api.Room) {
	a.t.Helper()
	var res api.RegisterSessionResponse
	if s := a.apiAs(devToken, "POST", "/api/v1/sessions", api.RegisterSessionRequest{
		Harness: api.HarnessClaudeCode, HarnessSessionID: harnessID, Repo: repo,
		Attributes: []api.Attribute{{Name: "ticket", Label: "Ticket", Value: "ABC-1"}, {Name: "note", Label: "Note", Value: "**owner only** <b>x</b>", Visibility: api.VisibleToOwner}},
		AutoJoin:   []api.RoomRef{{Kind: api.RoomRepo, Key: repo}}}, &res); s != http.StatusOK {
		a.t.Fatalf("register: %d", s)
	}
	for _, r := range res.Rooms {
		if r.Kind == api.RoomRepo {
			return res.Session, r
		}
	}
	a.t.Fatalf("no repo room in %+v", res.Rooms)
	return api.Session{}, api.Room{}
}

func TestLoginFlowAndLogout(t *testing.T) {
	a := newApp(t, options{})
	b := a.login("alice", "acme-devs")
	_, body, _ := b.get("/rooms")
	if !strings.Contains(body, "Alice") || !strings.Contains(body, `aria-current="page"`) {
		t.Fatalf("rooms page: %s", body)
	}

	// The cookie is Secure, HttpOnly, SameSite=Lax and host-only.
	req, _ := http.NewRequest("GET", a.url+"/auth/login", nil)
	resp, err := b.stay.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	set := resp.Header.Get("Set-Cookie")
	for _, want := range []string{"__Host-barcamp_auth=", "Path=/", "HttpOnly", "Secure", "SameSite=Lax"} {
		if !strings.Contains(set, want) {
			t.Errorf("state cookie %q lacks %s", set, want)
		}
	}
	if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, a.idp.URL+"/authorize?") ||
		!strings.Contains(loc, "code_challenge_method=S256") || !strings.Contains(loc, "nonce=") {
		t.Errorf("authorize URL %s", loc)
	}

	// Signing out needs the CSRF token and ends the session.
	if s, _, _ := b.post("/auth/logout", nil); s != http.StatusForbidden {
		t.Fatalf("logout without token: %d", s)
	}
	s, loc, _ := b.post("/auth/logout", url.Values{"csrf": {b.csrf()}})
	if s != http.StatusSeeOther || loc != "/signed-out" {
		t.Fatalf("logout: %d %s", s, loc)
	}
	req, _ = http.NewRequest("GET", a.url+"/rooms", nil)
	resp, err = b.stay.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), "/auth/login?return=") {
		t.Fatalf("after logout: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}

	// A sign-in sends the person back where they wanted to go.
	if s, _, final := b.get("/search?q=x"); s != http.StatusOK || final != "/search" {
		t.Fatalf("return after sign-in: %d %s", s, final)
	}
}

func TestCallbackRejects(t *testing.T) {
	a := newApp(t, options{})
	a.idp.SignInAs("alice")
	b := a.browser()
	if s, _, _ := b.get("/auth/callback?code=x&state=y"); s != http.StatusUnauthorized {
		t.Fatalf("callback without a started sign-in: %d", s)
	}

	// Start a sign-in, then come back with another state.
	req, _ := http.NewRequest("GET", a.url+"/auth/login", nil)
	resp, err := b.stay.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	req, _ = http.NewRequest("GET", resp.Header.Get("Location"), nil)
	resp, err = b.stay.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	back, _ := url.Parse(resp.Header.Get("Location"))
	q := back.Query()
	q.Set("state", "forged")
	back.RawQuery = q.Encode()
	if s, _, _ := b.get(back.RequestURI()); s != http.StatusUnauthorized {
		t.Fatalf("forged state: %d", s)
	}
	if s, _, final := b.get("/rooms"); s != http.StatusOK || final != "/rooms" {
		t.Fatalf("a fresh sign-in still works: %d %s", s, final)
	}

	// An open redirect through return= is refused.
	b2 := a.browser()
	if _, _, final := b2.get("/auth/login?return=//evil.example.org/x"); final != "/rooms" {
		t.Fatalf("return to another site: landed on %s", final)
	}
}

func TestWebGroup(t *testing.T) {
	a := newApp(t, options{group: "barcamp-users"})
	a.idp.SetUser("mallory", oidctest.User{Groups: []string{"acme-devs"}})
	a.idp.SignInAs("mallory")
	b := a.browser()
	if s, _, _ := b.get("/rooms"); s != http.StatusForbidden {
		t.Fatalf("outside the web group: %d", s)
	}
	if s, _, _ := a.login("alice", "barcamp-users").get("/rooms"); s != http.StatusOK {
		t.Fatalf("in the web group: %d", s)
	}
}

func TestCSRFRejected(t *testing.T) {
	a := newApp(t, options{})
	_, room := a.repoRoom("dev:alice:acme-devs", "a1", "acme/api")
	b := a.login("alice", "acme-devs")
	form := url.Values{"kind": {"note"}, "body": {"hello"}}
	if s, _, _ := b.post("/rooms/"+room.ID+"/messages", form); s != http.StatusForbidden {
		t.Fatalf("no token: %d", s)
	}
	form.Set("csrf", "wrong")
	if s, _, _ := b.post("/rooms/"+room.ID+"/messages", form); s != http.StatusForbidden {
		t.Fatalf("wrong token: %d", s)
	}
	form.Set("csrf", b.csrf())
	if s, _, _ := b.post("/rooms/"+room.ID+"/messages", form, "Sec-Fetch-Site", "cross-site"); s != http.StatusForbidden {
		t.Fatalf("cross-site with token: %d", s)
	}
	// Another person's token does not work either.
	other := a.login("bob", "acme-devs")
	bad := url.Values{"kind": {"note"}, "body": {"x"}, "csrf": {other.csrf()}}
	if s, _, _ := b.post("/rooms/"+room.ID+"/messages", bad); s != http.StatusForbidden {
		t.Fatalf("someone else's token: %d", s)
	}
	if s, loc, _ := b.post("/rooms/"+room.ID+"/messages", form); s != http.StatusSeeOther || loc != "/rooms/"+room.ID {
		t.Fatalf("with token: %d %s", s, loc)
	}
	var msgs []api.Message
	a.apiAs("dev:alice:acme-devs", "GET", "/api/v1/rooms/"+room.ID+"/messages", nil, &msgs)
	if len(msgs) != 1 || msgs[0].Author.Person != "alice" || msgs[0].Author.SessionID != "" {
		t.Fatalf("posted %+v", msgs)
	}
}

func TestPermissions(t *testing.T) {
	a := newApp(t, options{})
	_, room := a.repoRoom("dev:alice:acme-devs", "a1", "acme/api")
	alice := a.login("alice", "acme-devs")
	bob := a.login("bob")

	form := url.Values{"kind": {"warning"}, "body": {"<script>alert(1)</script> **bold**"}, "csrf": {alice.csrf()}, "key": {"k1"}}
	for range 2 { // resubmitted: one message
		if s, _, body := alice.post("/rooms/"+room.ID+"/messages", form); s != http.StatusSeeOther {
			t.Fatalf("post: %d %s", s, body)
		}
	}
	var msgs []api.Message
	a.apiAs("dev:alice:acme-devs", "GET", "/api/v1/rooms/"+room.ID+"/messages", nil, &msgs)
	if len(msgs) != 1 {
		t.Fatalf("resubmitted form posted %d messages", len(msgs))
	}

	_, body, _ := alice.get("/rooms/" + room.ID)
	if strings.Contains(body, "<script>alert") || !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt; **bold**") {
		t.Fatalf("message body not escaped as text: %s", body)
	}
	if !strings.Contains(body, "kept for 90 days") || !strings.Contains(body, "kind-warning") {
		t.Fatalf("no retention or kind marker: %s", body)
	}

	// Bob may not read the repository: no room in the list, no page, no
	// presence, no deleting alice's message.
	if _, body, _ := bob.get("/rooms"); strings.Contains(body, "acme/api") {
		t.Fatal("bob lists acme/api")
	}
	if s, body, _ := bob.get("/rooms/" + room.ID); s != http.StatusNotFound || strings.Contains(body, "alert(1)") {
		t.Fatalf("bob's room view: %d", s)
	}
	if s, _, _ := bob.get("/rooms/"+room.ID+"/presence", "HX-Request", "true"); s != http.StatusNotFound {
		t.Fatalf("bob's presence: %d", s)
	}
	if s, _, _ := bob.post("/messages/"+msgs[0].ID+"/delete", url.Values{"csrf": {bob.csrf()}}); s != http.StatusNotFound {
		t.Fatalf("bob deletes alice's message: %d", s)
	}
	// Carol reads the room but deletes only her own messages.
	carol := a.login("carol", "acme-devs")
	if s, _, _ := carol.post("/messages/"+msgs[0].ID+"/delete", url.Values{"csrf": {carol.csrf()}}); s != http.StatusNotFound {
		t.Fatalf("carol deletes alice's message: %d", s)
	}
	a.apiAs("dev:alice:acme-devs", "GET", "/api/v1/rooms/"+room.ID+"/messages", nil, &msgs)
	if len(msgs) != 1 {
		t.Fatal("someone else deleted alice's message")
	}

	// An administrator deletes anything.
	admin := a.login("root", "admins", "acme-devs")
	if s, loc, _ := admin.post("/messages/"+msgs[0].ID+"/delete", url.Values{"csrf": {admin.csrf()}, "return": {"/rooms/" + room.ID}}); s != http.StatusSeeOther || loc != "/rooms/"+room.ID {
		t.Fatalf("admin delete: %d %s", s, loc)
	}
	if _, err := a.st.GetTombstone(context.Background(), msgs[0].ID); err != nil {
		t.Fatalf("no tombstone: %v", err)
	}
}

func TestPages(t *testing.T) {
	a := newApp(t, options{})
	sess, room := a.repoRoom("dev:alice:acme-devs", "a1", "acme/api")
	alice := a.login("alice", "acme-devs")
	token := alice.csrf()
	alice.post("/rooms/"+room.ID+"/messages", url.Values{"kind": {"question"}, "body": {"why?"}, "mention": {sess.ID}, "csrf": {token}})
	var msgs []api.Message
	a.apiAs("dev:alice:acme-devs", "GET", "/api/v1/rooms/"+room.ID+"/messages", nil, &msgs)
	root := msgs[0]

	// Room: presence, thread, reply.
	_, body, _ := alice.get("/rooms/" + room.ID)
	for _, want := range []string{"Around the fire · 1", `hx-get="/rooms/` + room.ID + `/presence"`, "why?", "?thread=" + root.ID} {
		if !strings.Contains(body, want) {
			t.Errorf("room page lacks %q", want)
		}
	}
	s, frag, _ := alice.get("/rooms/"+room.ID+"/presence", "HX-Request", "true")
	if s != http.StatusOK || strings.Contains(frag, "<html") || !strings.Contains(frag, "/sessions/"+sess.ID) {
		t.Fatalf("presence fragment: %d %s", s, frag)
	}
	s, loc, _ := alice.post("/rooms/"+room.ID+"/messages", url.Values{"kind": {"answer"}, "body": {"because"}, "thread": {root.ID}, "csrf": {token}})
	if s != http.StatusSeeOther || loc != "/rooms/"+room.ID+"?thread="+root.ID {
		t.Fatalf("reply: %d %s", s, loc)
	}
	_, body, _ = alice.get(loc)
	body = body[strings.Index(body, `id="thread-h"`):]
	if i, j := strings.Index(body, "why?"), strings.Index(body, "because"); i < 0 || j < i {
		t.Fatalf("thread page: %s", body)
	}
	if s, _, _ := alice.post("/rooms/"+room.ID+"/messages", url.Values{"kind": {"shout"}, "body": {"x"}, "csrf": {token}}); s != http.StatusBadRequest {
		t.Fatalf("bad kind: %d", s)
	}

	// Sessions by repository; bob may not read the repository.
	_, body, _ = alice.get("/sessions?repo=acme/api")
	if !strings.Contains(body, "/sessions/"+sess.ID) || !strings.Contains(body, `href="/sessions?attribute=ticket=ABC-1"`) || !strings.Contains(body, "Ticket") {
		t.Fatalf("sessions page: %s", body)
	}
	_, body, _ = alice.get("/sessions?attribute=ticket%3DABC-1")
	if !strings.Contains(body, "/sessions/"+sess.ID) || !strings.Contains(body, `value="ticket=ABC-1"`) {
		t.Fatalf("sessions by attribute: %s", body)
	}
	if _, body, _ = alice.get("/sessions?attribute=ticket%3DABC-2"); strings.Contains(body, "/sessions/"+sess.ID) {
		t.Fatalf("sessions by another attribute value: %s", body)
	}
	_, body, _ = alice.get("/sessions/" + sess.ID)
	if !strings.Contains(body, `<span class="detail">Ticket: `) || !strings.Contains(body, "**owner only** &lt;b&gt;x&lt;/b&gt;") {
		t.Fatalf("session page lacks its attributes: %s", body)
	}
	if _, body, _ = a.login("carl", "acme-devs").get("/sessions/" + sess.ID); !strings.Contains(body, `<span class="detail">Ticket: `) || strings.Contains(body, "owner only") {
		t.Fatalf("another reader's session page: %s", body)
	}
	if s, _, _ := a.login("bob").get("/sessions/" + sess.ID); s != http.StatusNotFound {
		t.Fatalf("bob reads alice's session: %d", s)
	}

	// Mine: workstations, messages, range deletion, revocation.
	_, body, _ = alice.get("/me")
	for _, want := range []string{"dev", "why?", "because", "Nobody else read your transcripts"} {
		if !strings.Contains(body, want) {
			t.Errorf("mine lacks %q", want)
		}
	}
	now := time.Now().UTC()
	s, loc, _ = alice.post("/me/purge", url.Values{"csrf": {token},
		"since": {now.Add(-time.Hour).Format("2006-01-02T15:04")}, "until": {now.Add(time.Hour).Format("2006-01-02T15:04")}})
	if s != http.StatusSeeOther || loc != "/me?messages=2&summaries=0&turns=0" {
		t.Fatalf("range delete: %d %s", s, loc)
	}
	if _, body, _ := alice.get(loc); !strings.Contains(body, "Deleted 2 messages, no transcript parts and no summaries") {
		t.Fatalf("after range delete: %s", body)
	}
	var wss []api.Workstation
	a.apiAs("dev:alice:acme-devs", "GET", "/api/v1/workstations", nil, &wss)
	if s, loc, _ := alice.post("/me/workstations/"+wss[0].ID+"/revoke", url.Values{"csrf": {token}}); s != http.StatusSeeOther || loc != "/me?revoked=1" {
		t.Fatalf("revoke: %d %s", s, loc)
	}

	// Admin.
	if s, _, _ := alice.get("/admin"); s != http.StatusForbidden {
		t.Fatalf("alice on admin: %d", s)
	}
	if s, body, _ := a.login("root", "admins").get("/admin"); s != http.StatusOK || !strings.Contains(body, "90 days") {
		t.Fatalf("admin page: %d %s", s, body)
	}
}

// Chat messages render as sanitized Markdown in rooms and threads.
func TestRoomMarkdown(t *testing.T) {
	a := newApp(t, options{})
	_, room := a.repoRoom("dev:alice:acme-devs", "a1", "acme/api")
	alice := a.login("alice", "acme-devs")
	body := "Use `make test`:\n\n1. **build**\n2. run\n\n<img src=x onerror=alert(1)> [x](javascript:alert(1)) https://example.org"
	alice.post("/rooms/"+room.ID+"/messages", url.Values{"kind": {"note"}, "body": {body}, "csrf": {alice.csrf()}})
	var msgs []api.Message
	a.apiAs("dev:alice:acme-devs", "GET", "/api/v1/rooms/"+room.ID+"/messages", nil, &msgs)
	if len(msgs) == 0 {
		t.Fatal("message not posted")
	}
	for _, page := range []string{"/rooms/" + room.ID, "/rooms/" + room.ID + "?thread=" + msgs[0].ID} {
		_, html, _ := alice.get(page)
		for _, want := range []string{
			`<div class="body md">`, "Use <code>make test</code>:", "<li><strong>build</strong></li>",
			"&lt;img src=x onerror=alert(1)&gt;",
			`<a href="https://example.org" rel="nofollow noopener noreferrer">https://example.org</a>`,
		} {
			if !strings.Contains(html, want) {
				t.Errorf("%s lacks %q", page, want)
			}
		}
		if strings.Contains(html, "<img") || strings.Contains(html, `href="javascript`) {
			t.Errorf("%s renders unsafe markup", page)
		}
	}
}

func TestStaticAndHeaders(t *testing.T) {
	a := newApp(t, options{})
	resp, err := a.ts.Client().Get(a.url + "/static/htmx-" + web.HTMXVersion + ".min.js")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Cache-Control"), "immutable") {
		t.Fatalf("htmx: %d %s", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}
	// Browsers ask for /favicon.ico before signing in; it was a 404.
	resp, err = a.ts.Client().Get(a.url + "/favicon.ico")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/svg+xml" {
		t.Fatalf("favicon: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	b := a.login("alice")
	req, _ := http.NewRequest("GET", a.url+"/rooms", nil)
	resp, err = b.follow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe") {
		t.Fatalf("CSP %q", csp)
	}
	if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("X-Frame-Options") != "DENY" {
		t.Fatalf("headers %v", resp.Header)
	}
	// The API stays reachable through the same handler.
	if s := a.apiAs("dev:alice", "GET", "/api/v1/rooms", nil, nil); s != http.StatusOK {
		t.Fatalf("API through the web handler: %d", s)
	}
	if s, _, _ := b.get("/no-such-page"); s != http.StatusNotFound {
		t.Fatalf("unknown page: %d", s)
	}
	// The header carries the logo mark next to the name, drawn in the text colour so it follows the colour scheme.
	if s, body, _ := b.get("/rooms"); s != http.StatusOK || !strings.Contains(body, `class="brand-mark"`) || !strings.Contains(body, `fill="currentColor"`) {
		t.Fatalf("logo in the header: %d", s)
	}
}

// A web session's groups follow the identity provider through its refresh
// token, and stale groups stop counting.
func TestWebSessionGroupsRefresh(t *testing.T) {
	a := newApp(t, options{refresh: true, freshness: auth.Freshness{MaxAge: 2 * time.Hour}})
	admin := a.login("root", "admins")
	if s, _, _ := admin.get("/admin"); s != http.StatusOK {
		t.Fatalf("admin: %d", s)
	}
	a.idp.SetUser("root", oidctest.User{Groups: []string{}})
	ctx := context.Background()
	// Make the session due by moving its refresh time back.
	backdate := func(ago string) {
		t.Helper()
		if err := a.st.SetPersonGroups(ctx, "root", "Root", []string{"admins"}); err != nil {
			t.Fatal(err)
		}
		if _, err := a.pool.Exec(ctx, `UPDATE web_sessions SET groups_refreshed_at = now() - $1::interval,
			refresh_attempted_at = NULL WHERE person = 'root'`, ago); err != nil {
			t.Fatal(err)
		}
	}
	backdate("61 minutes")
	if err := a.srv.RefreshGroups(ctx); err != nil {
		t.Fatal(err)
	}
	if a.idp.Refreshes() != 1 {
		t.Fatalf("refreshes %d", a.idp.Refreshes())
	}
	if s, _, _ := admin.get("/admin"); s != http.StatusForbidden {
		t.Fatalf("admin after removal: %d", s)
	}
	// Stale groups do not count even without a refresh.
	backdate("3 hours")
	if s, _, _ := admin.get("/admin"); s != http.StatusForbidden {
		t.Fatalf("stale admin: %d", s)
	}
}
