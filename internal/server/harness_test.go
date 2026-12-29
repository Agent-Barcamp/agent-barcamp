package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/fanout"
	"github.com/Agent-Barcamp/agent-barcamp/internal/providers"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
	"github.com/Agent-Barcamp/agent-barcamp/internal/testdb"
)

// replica is one server instance of a test cluster.
type replica struct {
	srv  *Server
	ts   *httptest.Server
	pool *pgxpool.Pool
}

// fakeVerifier accepts "oidc:<person>" as an OIDC access token.
type fakeVerifier struct{}

func (fakeVerifier) Verify(_ context.Context, token string) (auth.Claims, error) {
	person, ok := strings.CutPrefix(token, "oidc:")
	if !ok {
		return auth.Claims{}, auth.ErrUnauthenticated
	}
	return auth.Claims{Person: person, DisplayName: strings.ToUpper(person), Groups: []string{"acme-devs"}}, nil
}

func testConfig() Config {
	return Config{
		DevAuth:             true,
		OperatorsGroup:      "ops",
		AdminsGroup:         "admins",
		SessionSilentEnd:    24 * time.Hour,
		TaskIdleClose:       14 * 24 * time.Hour,
		TaskRetention:       30 * 24 * time.Hour,
		RepoRetention:       90 * 24 * time.Hour,
		DirectRetention:     30 * 24 * time.Hour,
		TombstoneRetention:  365 * 24 * time.Hour,
		MaintenanceInterval: time.Hour,
		TurnRetention:       90 * 24 * time.Hour,
		SummaryRetention:    365 * 24 * time.Hour,
		AccessLogRetention:  365 * 24 * time.Hour,
		MaxTurnSize:         8 << 20,
		ScannerTimeout:      10 * time.Second,
		SummarizerMaxInput:  100_000,
	}
}

// newCluster starts n server replicas on one fresh database.
func newCluster(t *testing.T, n int, mod func(*Config)) []*replica {
	t.Helper()
	return newClusterWith(t, n, mod, nil)
}

// newClusterWith is newCluster with a hook that adds collaborators.
func newClusterWith(t *testing.T, n int, mod func(*Config), deps func(*Deps)) []*replica {
	t.Helper()
	url := testdb.URL(t)
	cfg := testConfig()
	if mod != nil {
		mod(&cfg)
	}
	access, err := providers.NewStatic(providers.StaticConfig{Rules: []providers.StaticRule{
		{Groups: []string{"acme-devs"}, Repos: []string{"acme/**"}},
		{People: []string{"carol"}, Repos: []string{"secret/**"}},
		// erin, in acme-devs too, reads both
		{People: []string{"erin"}, Repos: []string{"secret/**"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := providers.NewPattern(providers.DefaultKeyPattern)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var out []*replica
	for i := range n {
		ctx, cancel := context.WithCancel(context.Background())
		pool, err := store.Connect(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		fan := fanout.NewPostgres(pool, log)
		st := store.New(pool, fan)
		if i == 0 {
			if err := st.Migrate(ctx); err != nil {
				t.Fatal(err)
			}
			if err := st.EnsurePartitions(ctx, time.Now(), 2); err != nil {
				t.Fatal(err)
			}
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = fan.Run(ctx)
		}()
		<-fan.Ready()
		d := Deps{Store: st, Fanout: fan, Access: access, Tasks: tasks, Enrolment: fakeVerifier{}, Log: log}
		if deps != nil {
			deps(&d)
		}
		srv := New(cfg, d)
		srv.keepAlive = 50 * time.Millisecond
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(func() {
			ts.CloseClientConnections()
			ts.Close()
			cancel()
			<-done
			pool.Close()
		})
		out = append(out, &replica{srv: srv, ts: ts, pool: pool})
	}
	return out
}

// client calls the API as one bearer token.
type client struct {
	t     *testing.T
	base  string
	token string
	// lastErr is the api.Error of the last non-2xx answer.
	lastErr api.Error
}

func (r *replica) client(t *testing.T, token string) *client {
	return &client{t: t, base: r.ts.URL, token: token}
}

// do sends a request and decodes a JSON answer into out (if not nil). It
// returns the status code.
func (c *client) do(method, path string, body, out any, header ...string) int {
	c.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			c.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, rd)
	if err != nil {
		c.t.Fatal(err)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		c.lastErr = api.Error{}
		if err := json.Unmarshal(data, &c.lastErr); err != nil || c.lastErr.Code == "" {
			c.t.Errorf("%s %s: %d without api.Error: %s", method, path, resp.StatusCode, data)
		}
		if ep, ok := out.(*api.Error); ok {
			*ep = c.lastErr
		}
		return resp.StatusCode
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			c.t.Fatalf("%s %s: decode %s: %v", method, path, data, err)
		}
	}
	return resp.StatusCode
}

// must is do that fails the test unless the status is want.
func (c *client) must(want int, method, path string, body, out any, header ...string) {
	c.t.Helper()
	if got := c.do(method, path, body, out, header...); got != want {
		c.t.Fatalf("%s %s: status %d, want %d (%+v)", method, path, got, want, c.lastErr)
	}
}

// enrol enrols a workstation through development authentication and
// returns a client with its credential.
func (c *client) enrol(name string) *client {
	c.t.Helper()
	var res api.EnrolWorkstationResponse
	c.must(http.StatusOK, "POST", "/api/v1/workstations", api.EnrolWorkstationRequest{Name: name}, &res)
	return &client{t: c.t, base: c.base, token: res.Credential}
}

// ticketKey is the ticket of the example session configuration
// (docs/session-attributes.md).
var ticketKey = regexp.MustCompile(`[A-Z][A-Z0-9]+-\d+`)

// register registers a session as a helper with the example session
// configuration does: branch and ticket attributes, and the rooms of the
// repository, the ticket and general.
func (c *client) register(harnessID, repo, branch string) api.RegisterSessionResponse {
	c.t.Helper()
	ticket := ticketKey.FindString(branch)
	var res api.RegisterSessionResponse
	c.must(http.StatusOK, "POST", "/api/v1/sessions", api.RegisterSessionRequest{
		Harness: api.HarnessClaudeCode, HarnessSessionID: harnessID, Repo: repo,
		Attributes: []api.Attribute{{Name: "branch", Value: branch}, {Name: "ticket", Value: ticket}},
	}, &res)
	return res
}

func (c *client) post(req api.PostMessageRequest, header ...string) api.Message {
	c.t.Helper()
	var m api.Message
	c.must(http.StatusOK, "POST", "/api/v1/messages", req, &m, header...)
	return m
}

// postedElsewhere stores a message about a scope in the room of a repository
// the scope does not name, as helpers before 0.18.0 could post. It is pinned
// like a note or a warning.
func postedElsewhere(t *testing.T, r *replica, repo, person string, kind api.MessageKind, body string, sc api.Scope) {
	t.Helper()
	ctx := context.Background()
	room, err := r.srv.Store.EnsureRoom(ctx, api.RoomRepo, repo, "")
	if err == nil {
		_, _, err = r.srv.Store.PostMessage(ctx, store.NewMessage{RoomID: room.ID, Author: api.Principal{Person: person},
			Kind: kind, Body: body, Scope: &sc, Pin: kind != api.KindQuestion, ExpiresAt: time.Now().Add(time.Hour)},
			func(store.Room, []store.Session, store.Message) []api.Delivery { return nil })
	}
	if err != nil {
		t.Fatal(err)
	}
}

// sseEvent is one event read from the stream.
type sseEvent struct {
	ID    string
	HasID bool
	Type  string
	Event api.Event
}

// stream is an open event stream.
type stream struct {
	t          *testing.T
	resp       *http.Response
	events     chan sseEvent
	keepAlives chan struct{}
}

// stream opens the event stream; lastID "" starts at the current end.
func (c *client) stream(lastID string) (*stream, int, api.Error) {
	c.t.Helper()
	req, _ := http.NewRequest("GET", c.base+"/api/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "text/event-stream")
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		defer func() { _ = resp.Body.Close() }()
		var e api.Error
		_ = json.NewDecoder(resp.Body).Decode(&e)
		return nil, resp.StatusCode, e
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		c.t.Fatalf("content type %q", ct)
	}
	s := &stream{t: c.t, resp: resp, events: make(chan sseEvent, 100), keepAlives: make(chan struct{}, 100)}
	go s.read()
	c.t.Cleanup(s.close)
	return s, resp.StatusCode, api.Error{}
}

func (s *stream) read() {
	defer close(s.events)
	sc := bufio.NewScanner(s.resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	var cur sseEvent
	var data string
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if data != "" {
				if err := json.Unmarshal([]byte(data), &cur.Event); err != nil {
					panic(err)
				}
				s.events <- cur
			}
			cur, data = sseEvent{}, ""
		case strings.HasPrefix(line, ":"):
			select {
			case s.keepAlives <- struct{}{}:
			default:
			}
		case strings.HasPrefix(line, "id: "):
			cur.ID, cur.HasID = strings.TrimPrefix(line, "id: "), true
		case strings.HasPrefix(line, "event: "):
			cur.Type = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimPrefix(line, "data: ")
		}
	}
}

func (s *stream) close() { _ = s.resp.Body.Close() }

// next returns the next event of a type, skipping others.
func (s *stream) next(typ api.EventType) sseEvent {
	s.t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-s.events:
			if !ok {
				s.t.Fatalf("stream ended while waiting for %s", typ)
			}
			if ev.Type == string(typ) {
				return ev
			}
		case <-timeout:
			s.t.Fatalf("no %s event within 5s", typ)
		}
	}
}

// none checks that no event of a type arrives within d.
func (s *stream) none(typ api.EventType, d time.Duration) {
	s.t.Helper()
	timeout := time.After(d)
	for {
		select {
		case ev, ok := <-s.events:
			if !ok {
				return
			}
			if ev.Type == string(typ) {
				s.t.Fatalf("unexpected %s event: %+v", typ, ev.Event)
			}
		case <-timeout:
			return
		}
	}
}

// fixturePost uses a dedicated session for tests that only need room content.
func (c *client) fixturePost(req api.PostMessageRequest, header ...string) api.Message {
	c.t.Helper()
	var res api.RegisterSessionResponse
	c.must(http.StatusOK, "POST", "/api/v1/sessions", api.RegisterSessionRequest{Harness: api.HarnessCodex, HarnessSessionID: "fixture", Attributes: []api.Attribute{}}, &res)
	req.SessionID = res.Session.ID
	return c.post(req, header...)
}
