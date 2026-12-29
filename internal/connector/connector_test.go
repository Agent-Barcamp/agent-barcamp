package connector

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client"
	"github.com/Agent-Barcamp/agent-barcamp/internal/fanout"
	"github.com/Agent-Barcamp/agent-barcamp/internal/providers"
	"github.com/Agent-Barcamp/agent-barcamp/internal/server"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
	"github.com/Agent-Barcamp/agent-barcamp/internal/testdb"
)

// fakeKubernetes reviews tokens "<namespace>.<service account>.<audience>"
// as that service account for that audience.
func fakeKubernetes(t *testing.T) (url, caFile, tokenFile string) {
	t.Helper()
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var review struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
			Spec       struct {
				Token     string   `json:"token"`
				Audiences []string `json:"audiences"`
			} `json:"spec"`
			Status map[string]any `json:"status"`
		}
		_ = json.NewDecoder(r.Body).Decode(&review)
		parts := strings.Split(review.Spec.Token, ".")
		review.Status = map[string]any{"authenticated": false}
		if len(parts) == 3 && slices.Contains(review.Spec.Audiences, parts[2]) && r.Header.Get("Authorization") == "Bearer server-own" {
			review.Status = map[string]any{"authenticated": true, "audiences": []string{parts[2]},
				"user": map[string]any{"username": "system:serviceaccount:" + parts[0] + ":" + parts[1]}}
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(review)
	}))
	t.Cleanup(ts.Close)
	dir := t.TempDir()
	caFile, tokenFile = filepath.Join(dir, "ca.crt"), filepath.Join(dir, "token")
	writeFile(t, caFile, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw})))
	writeFile(t, tokenFile, "server-own")
	return ts.URL, caFile, tokenFile
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// barcamp is the real server on a fresh database, with dev auth for people
// and TokenReview for the connector's service account agents/connector.
type barcamp struct {
	url  string
	pool *pgxpool.Pool
	// turns records transcript uploads when memory is on.
	mu     sync.Mutex
	memory bool
	turns  []api.UploadTurnRequest
}

func startServer(t *testing.T, memory bool, config ...func(*server.Config)) *barcamp {
	t.Helper()
	dbURL := testdb.URL(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	pool, err := store.Connect(ctx, dbURL)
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
	apiURL, caFile, tokenFile := fakeKubernetes(t)
	reviewer, err := auth.NewTokenReview(auth.TokenReviewConfig{
		APIServer: apiURL, CAFile: caFile, TokenFile: tokenFile,
		Services: []auth.Service{{Namespace: "agents", ServiceAccount: "connector", Name: "cluster-agents", Team: "platform",
			Repositories: []string{"acme/api"}, Tickets: []string{"PROJ-7"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := server.Config{
		DevAuth: true, OperatorsGroup: "ops", AdminsGroup: "admins",
		TaskIdleClose: 14 * 24 * time.Hour, TaskRetention: 30 * 24 * time.Hour, RepoRetention: 90 * 24 * time.Hour,
		DirectRetention: 30 * 24 * time.Hour, TombstoneRetention: 365 * 24 * time.Hour, MaintenanceInterval: time.Hour,
	}
	for _, f := range config {
		f(&cfg)
	}
	srv := server.New(cfg, server.Deps{Store: st, Fanout: fan, Access: access, Tasks: tasks, ServiceAccounts: reviewer, Log: log})
	b := &barcamp{memory: memory, pool: pool}
	h := srv.Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/turns/") && b.memory {
			var req api.UploadTurnRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			b.mu.Lock()
			b.turns = append(b.turns, req)
			b.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		ts.CloseClientConnections()
		ts.Close()
		cancel()
		<-done
		pool.Close()
	})
	b.url = ts.URL
	return b
}

// fakeAgent is an A2A 1.0 agent. Each message starts a task that answers
// with reply(text) once release is closed (or at once when it is nil).
type fakeAgent struct {
	t       *testing.T
	url     string
	reply   func(text string) string
	release chan struct{}

	mu       sync.Mutex
	received []received
	tasks    map[string]*fakeTask
	canceled []string
}

type received struct {
	Text, ContextID, MessageID, Auth string
}

type fakeTask struct {
	id, contextID, state, text string
}

func newFakeAgent(t *testing.T, reply func(string) string) *fakeAgent {
	a := &fakeAgent{t: t, reply: reply, tasks: map[string]*fakeTask{}}
	ts := httptest.NewServer(http.HandlerFunc(a.serve))
	t.Cleanup(ts.Close)
	a.url = ts.URL + "/agents/agents/helper"
	return a
}

func (a *fakeAgent) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("A2A-Version") != "1.0" {
		http.Error(w, "version", http.StatusBadRequest)
		return
	}
	var req struct {
		ID     any             `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var result any
	a.mu.Lock()
	switch req.Method {
	case "SendMessage":
		var p struct {
			Message struct {
				MessageID string `json:"messageId"`
				ContextID string `json:"contextId"`
				Parts     []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"message"`
		}
		_ = json.Unmarshal(req.Params, &p)
		text := p.Message.Parts[0].Text
		a.received = append(a.received, received{Text: text, ContextID: p.Message.ContextID,
			MessageID: p.Message.MessageID, Auth: r.Header.Get("Authorization")})
		ctxID := p.Message.ContextID
		if ctxID == "" {
			ctxID = fmt.Sprintf("ctx-%d", len(a.received))
		}
		task := &fakeTask{id: fmt.Sprintf("task-%d", len(a.received)), contextID: ctxID, state: "TASK_STATE_WORKING"}
		a.tasks[task.id] = task
		release := a.release
		go func() {
			if release != nil {
				<-release
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if task.state == "TASK_STATE_WORKING" {
				task.state, task.text = "TASK_STATE_COMPLETED", a.reply(text)
			}
		}()
		result = map[string]any{"task": task.wire()}
	case "GetTask", "CancelTask":
		var p struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(req.Params, &p)
		task, ok := a.tasks[p.ID]
		if !ok {
			a.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID,
				"error": map[string]any{"code": -32001, "message": "task not found"}})
			return
		}
		if req.Method == "CancelTask" {
			task.state = "TASK_STATE_CANCELED"
			a.canceled = append(a.canceled, p.ID)
		}
		result = task.wire()
	}
	a.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
}

func (t *fakeTask) wire() map[string]any {
	w := map[string]any{"id": t.id, "contextId": t.contextID, "status": map[string]any{"state": t.state}}
	if t.text != "" {
		w["artifacts"] = []any{map[string]any{"artifactId": "a", "parts": []any{map[string]any{"text": t.text}}}}
	}
	return w
}

func (a *fakeAgent) snapshot() ([]received, []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.received), slices.Clone(a.canceled)
}

// world is a server, a connector with one participant "helper" for the
// repository acme/api, and alice, a person with a session in it.
type world struct {
	t     *testing.T
	b     *barcamp
	agent *fakeAgent
	cfg   Config
	alice *client.Client
	asker api.Session
	// olga is an operator who reads acme/api, and so every session there.
	olga    *client.Client
	botID   string
	stopped chan error
	cancel  context.CancelFunc
}

func newWorld(t *testing.T, agent *fakeAgent, memory bool, mod func(*Participant), config ...func(*server.Config)) *world {
	t.Helper()
	b := startServer(t, memory, config...)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "server-token"), "agents.connector.agent-barcamp\n")
	writeFile(t, filepath.Join(dir, "agent-token"), "agents.connector.kagent\n")
	cfg := Config{
		Server: b.url, ServerTokenFile: filepath.Join(dir, "server-token"), AgentTokenFile: filepath.Join(dir, "agent-token"),
		HeartbeatInterval: Duration(100 * time.Millisecond),
		Participants: []Participant{{Name: "helper", Endpoint: agent.url,
			Repositories: []string{"acme/api"}, Tickets: []string{"PROJ-7"},
			PollInterval: Duration(20 * time.Millisecond)}},
	}
	if mod != nil {
		mod(&cfg.Participants[0])
	}
	if err := cfg.complete(); err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, b: b, agent: agent, cfg: cfg, olga: client.New(b.url, "dev:olga:ops,acme-devs")}
	w.start()
	t.Cleanup(w.stop)

	ctx := context.Background()
	w.alice, w.asker = w.session("alice", "a1")
	w.botID = w.eventually("the agent's session", func() (string, bool) {
		var list []api.Session
		if err := w.olga.Do(ctx, http.MethodGet, "/api/v1/sessions?person=team:platform", nil, &list, nil); err != nil {
			t.Fatal(err)
		}
		for _, s := range list {
			if s.Harness == api.HarnessA2A && s.HarnessSessionID == "helper" {
				return s.ID, true
			}
		}
		return "", false
	})
	return w
}

// session enrols a workstation of a person and registers a session in
// acme/api on it.
func (w *world) session(person, id string) (*client.Client, api.Session) {
	w.t.Helper()
	ctx := context.Background()
	ws, err := client.New(w.b.url, "dev:"+person+":acme-devs").EnrolWorkstation(ctx, api.EnrolWorkstationRequest{Name: id})
	if err != nil {
		w.t.Fatal(err)
	}
	c := client.New(w.b.url, ws.Credential)
	res, err := c.RegisterSession(ctx, api.RegisterSessionRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: id,
		Repo: "acme/api", Attributes: []api.Attribute{}})
	if err != nil {
		w.t.Fatal(err)
	}
	return c, res.Session
}

// start runs a connector, and stop ends it as a restart of its pod does.
func (w *world) start() {
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel, w.stopped = cancel, make(chan error, 1)
	conn, stopped := New(w.cfg, slog.New(slog.NewTextHandler(io.Discard, nil))), w.stopped
	go func() { stopped <- conn.Run(ctx) }()
}

func (w *world) stop() {
	if w.cancel == nil {
		return
	}
	w.cancel()
	w.cancel = nil
	select {
	case err := <-w.stopped:
		if err != nil {
			w.t.Errorf("connector: %v", err)
		}
	case <-time.After(10 * time.Second):
		w.t.Error("connector did not stop")
	}
}

// declared waits until the agent holds n responsibilities and returns them.
func (w *world) declared(n int) []api.Responsibility {
	w.t.Helper()
	var list []api.Responsibility
	w.eventually(fmt.Sprintf("%d responsibilities of the agent", n), func() (string, bool) {
		if err := w.olga.Do(context.Background(), http.MethodGet, "/api/v1/sessions/"+w.botID+"/responsibilities",
			nil, &list, nil); err != nil {
			w.t.Fatal(err)
		}
		return "", len(list) == n
	})
	return list
}

func (w *world) eventually(what string, f func() (string, bool)) string {
	w.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if v, ok := f(); ok {
			return v
		}
		time.Sleep(20 * time.Millisecond)
	}
	w.t.Fatalf("no %s within 10s", what)
	return ""
}

var (
	repoScope   = api.Scope{Kind: api.ScopeRepo, Repo: "acme/api"}
	ticketScope = api.Scope{Kind: api.ScopeTicket, Key: "PROJ-7"}
)

// ask posts alice's question about the repository, or as a reply in thread.
func (w *world) ask(body, thread string, mention bool) api.Message {
	w.t.Helper()
	req := api.PostMessageRequest{Body: body, ThreadID: thread}
	if thread == "" {
		req.Scope = &repoScope
	}
	if mention {
		req.Mentions = []string{w.botID}
	}
	return w.post(req)
}

func (w *world) post(req api.PostMessageRequest) api.Message {
	w.t.Helper()
	req.SessionID, req.Kind = w.asker.ID, api.KindQuestion
	m, err := w.alice.PostMessage(context.Background(), req, "")
	if err != nil {
		w.t.Fatal(err)
	}
	return m
}

// answer waits for the agent's answer threaded to a message.
func (w *world) answer(to api.Message) api.Message {
	w.t.Helper()
	thread := to.ThreadID
	if thread == "" {
		thread = to.ID
	}
	var found api.Message
	w.eventually("answer to "+to.Body, func() (string, bool) {
		for _, m := range w.answers(thread) {
			if m.Seq > to.Seq {
				found = m
				return "", true
			}
		}
		return "", false
	})
	return found
}

// answers lists the agent's messages in a thread.
func (w *world) answers(thread string) []api.Message {
	w.t.Helper()
	page, err := w.alice.Thread(context.Background(), thread, 0, 0, "")
	if client.StatusOf(err) == http.StatusNotFound {
		return nil // retracted
	}
	if err != nil {
		w.t.Fatal(err)
	}
	var out []api.Message
	for _, m := range page.Messages {
		if m.Author.SessionID == w.botID && m.ThreadID == thread {
			out = append(out, m)
		}
	}
	slices.Reverse(out)
	return out
}

// quiet checks that the agent has received n messages and no more for a
// while.
func (w *world) quiet(n int) {
	w.t.Helper()
	time.Sleep(500 * time.Millisecond)
	if got, _ := w.agent.snapshot(); len(got) != n {
		w.t.Fatalf("the agent received %d messages, want %d: %+v", len(got), n, got)
	}
}

func TestMentionWakesAgent(t *testing.T) {
	agent := newFakeAgent(t, func(text string) string { return "answer #" + fmt.Sprint(strings.Count(text, "?")) })
	w := newWorld(t, agent, true, nil)

	q := w.ask("who owns the api?", "", true)
	a := w.answer(q)
	if a.Kind != api.KindAnswer || a.ThreadID != q.ID || a.Body != "answer #1" {
		t.Fatalf("answer %+v", a)
	}
	if a.Author.Person != "team:platform" || a.Author.DisplayName != "cluster-agents" || !slices.Equal(a.Mentions, []string{w.asker.ID}) {
		t.Errorf("answer author %+v mentions %v", a.Author, a.Mentions)
	}
	got, _ := agent.snapshot()
	if len(got) != 1 || got[0].Auth != "Bearer agents.connector.kagent" || got[0].ContextID != "" ||
		!strings.Contains(got[0].Text, "who owns the api?") || !strings.Contains(got[0].Text, "about the repository acme/api") {
		t.Fatalf("agent received %+v", got)
	}

	// a follow-up in the thread continues the agent's conversation
	q2 := w.ask("and who is on call??", q.ID, true)
	w.answer(q2)
	got, _ = agent.snapshot()
	if len(got) != 2 || got[1].ContextID != "ctx-1" || got[1].MessageID == got[0].MessageID {
		t.Fatalf("follow-up %+v", got)
	}

	// without a mention the default trigger stays quiet, and holds nothing
	// that would bring it questions
	w.ask("anyone?", "", false)
	w.quiet(2)
	w.declared(0)

	// each turn is recorded as a transcript turn
	w.b.mu.Lock()
	turns := slices.Clone(w.b.turns)
	w.b.mu.Unlock()
	if len(turns) != 2 || turns[0].TurnSeq != q.Seq || len(turns[0].Entries) != 2 ||
		turns[0].Entries[0].Content != "who owns the api?" || turns[0].Entries[1].Content != "answer #1" {
		t.Fatalf("transcripts %+v", turns)
	}
}

// The question trigger declares that the participant works on what it names,
// so that questions about it reach it while nobody claims it.
func TestQuestionTrigger(t *testing.T) {
	agent := newFakeAgent(t, func(string) string { return "on it" })
	w := newWorld(t, agent, false, func(p *Participant) { p.Triggers = []string{TriggerQuestion} })
	for _, r := range w.declared(2) {
		if r.Kind != api.WorkingOn {
			t.Fatalf("the agent holds %+v", r)
		}
	}
	for _, q := range []api.Message{
		w.ask("does anyone know the api owner?", "", false),
		w.post(api.PostMessageRequest{Body: "what is left of the ticket?", Scope: &ticketScope}),
	} {
		if a := w.answer(q); a.Body != "on it" {
			t.Fatalf("answer %+v", a)
		}
	}
	got, _ := agent.snapshot()
	if !strings.Contains(got[1].Text, "about ticket PROJ-7") {
		t.Errorf("agent received %q", got[1].Text)
	}

	// it claims nothing, so a claimant takes the questions
	ctx := context.Background()
	bob, claimant := w.session("bob", "b1")
	var declared api.DeclareResponse
	if err := bob.Do(ctx, http.MethodPost, "/api/v1/sessions/"+claimant.ID+"/responsibilities",
		api.DeclareRequest{Kind: api.Claims, Scopes: []api.Scope{repoScope}}, &declared, nil); err != nil {
		t.Fatal(err)
	}
	w.ask("still anyone?", "", false)
	w.quiet(2)
}

// The declarations of the question trigger outlast the server's longest term
// and a restart of the connector.
func TestQuestionTriggerStays(t *testing.T) {
	const maxTerm = time.Second
	agent := newFakeAgent(t, func(string) string { return "still here" })
	w := newWorld(t, agent, false, func(p *Participant) { p.Triggers = []string{TriggerQuestion} },
		func(c *server.Config) { c.ResponsibilityMaxTerm = maxTerm })
	first := w.declared(2)
	time.Sleep(3 * maxTerm)
	for _, r := range w.declared(2) {
		if r.ExpiresAt.Before(first[0].ExpiresAt.Add(maxTerm)) {
			t.Fatalf("not renewed: %+v", r)
		}
	}
	// hours without activity
	if _, err := w.b.pool.Exec(context.Background(), `UPDATE responsibilities SET created_at = now() - interval '5 hours'`); err != nil {
		t.Fatal(err)
	}
	w.answer(w.ask("anyone after all this time?", "", false))

	w.stop()
	// what is asked meanwhile waits for it
	waiting := w.ask("anyone while it restarts?", "", false)
	w.start()
	w.answer(waiting)
	time.Sleep(2 * maxTerm)
	w.declared(2)
	w.answer(w.ask("anyone after the restart?", "", false))
}

// A direct message starts a turn, and the answer stays in the conversation.
func TestDirectMessage(t *testing.T) {
	agent := newFakeAgent(t, func(string) string { return "hello" })
	w := newWorld(t, agent, false, nil)
	// only the operators read the agent's session, so only they message it
	ctx := context.Background()
	ws, err := w.olga.EnrolWorkstation(ctx, api.EnrolWorkstationRequest{Name: "desk"})
	if err != nil {
		t.Fatal(err)
	}
	w.alice = client.New(w.b.url, ws.Credential)
	res, err := w.alice.RegisterSession(ctx, api.RegisterSessionRequest{Harness: api.HarnessClaudeCode,
		HarnessSessionID: "o1", Attributes: []api.Attribute{}})
	if err != nil {
		t.Fatal(err)
	}
	w.asker = res.Session
	q := w.post(api.PostMessageRequest{Body: "are you there?", ToSessionID: w.botID})
	if a := w.answer(q); a.Body != "hello" || !a.Direct {
		t.Fatalf("answer %+v", a)
	}
	if got, _ := agent.snapshot(); !strings.Contains(got[0].Text, "in a direct conversation") {
		t.Errorf("agent received %q", got[0].Text)
	}
}

// The answer is posted even when the asking session can no longer be
// mentioned.
func TestAnswerWithoutMention(t *testing.T) {
	agent := newFakeAgent(t, func(string) string { return "here you are" })
	agent.release = make(chan struct{})
	w := newWorld(t, agent, false, nil)
	q := w.ask("who owns the api?", "", true)
	w.eventually("the agent's task", func() (string, bool) {
		got, _ := agent.snapshot()
		return "", len(got) == 1
	})
	if err := w.alice.Do(context.Background(), http.MethodPut, "/api/v1/me/preferences",
		api.Preferences{Chat: api.PreferenceOff}, nil, nil); err != nil {
		t.Fatal(err)
	}
	close(agent.release)
	if a := w.answer(q); a.Body != "here you are" || len(a.Mentions) != 0 {
		t.Fatalf("answer %+v", a)
	}
}

// A question that needs a person's decision is not the agent's to answer.
func TestNeedsDecisionNotForwarded(t *testing.T) {
	agent := newFakeAgent(t, func(string) string { return "yes, go" })
	w := newWorld(t, agent, false, nil)
	w.post(api.PostMessageRequest{Scope: &repoScope, Body: "may I drop the table?", Mentions: []string{w.botID},
		NeedsDecision: true})
	// a plain question after it is answered, so the first one was passed over
	w.answer(w.ask("who owns the api?", "", true))
	if got, _ := agent.snapshot(); len(got) != 1 {
		t.Fatalf("the agent received %+v", got)
	}
}

func TestRetraction(t *testing.T) {
	agent := newFakeAgent(t, func(string) string { return "too late" })
	agent.release = make(chan struct{})
	w := newWorld(t, agent, false, nil)
	q := w.ask("what is the deploy key?", "", true)
	w.eventually("the agent's task", func() (string, bool) {
		got, _ := agent.snapshot()
		return "", len(got) == 1
	})
	if err := w.alice.DeleteMessage(context.Background(), q.ID); err != nil {
		t.Fatal(err)
	}
	w.eventually("the task's cancellation", func() (string, bool) {
		_, canceled := agent.snapshot()
		return "", len(canceled) == 1
	})
	close(agent.release)
	time.Sleep(300 * time.Millisecond)
	if a := w.answers(q.ID); len(a) != 0 {
		t.Fatalf("answered a retracted question: %+v", a)
	}
}

func TestAgentTimeout(t *testing.T) {
	agent := newFakeAgent(t, func(string) string { return "never" })
	agent.release = make(chan struct{})
	t.Cleanup(func() { close(agent.release) })
	w := newWorld(t, agent, false, func(p *Participant) { p.Timeout = Duration(300 * time.Millisecond) })
	q := w.ask("slow question?", "", true)
	a := w.answer(q)
	if !strings.Contains(a.Body, "did not answer within 300ms") {
		t.Fatalf("answer %+v", a)
	}
	if _, canceled := agent.snapshot(); len(canceled) != 1 {
		t.Errorf("timed-out task not cancelled: %v", canceled)
	}
}

func TestSecretInReplyBlocked(t *testing.T) {
	const key = "AKIAIOSFODNN7EXAMPLE"
	agent := newFakeAgent(t, func(string) string { return "use " + key })
	w := newWorld(t, agent, true, nil)
	q := w.ask("which key?", "", true)
	a := w.answer(q)
	if strings.Contains(a.Body, key) || !strings.Contains(a.Body, "withheld") || !strings.Contains(a.Body, "credential (") {
		t.Fatalf("answer %+v", a)
	}
	w.b.mu.Lock()
	defer w.b.mu.Unlock()
	for _, turn := range w.b.turns {
		for _, e := range turn.Entries {
			if strings.Contains(e.Content, key) {
				t.Fatalf("transcript holds the secret: %+v", turn)
			}
		}
	}
}

func TestSecretInQuestionNotForwarded(t *testing.T) {
	agent := newFakeAgent(t, func(string) string { return "ok" })
	w := newWorld(t, agent, false, nil)
	q := w.ask("is ghp_0123456789abcdefghijABCDEFGHIJ012345 still valid?", "", true)
	if a := w.answer(q); !strings.Contains(a.Body, "Not forwarded") {
		t.Fatalf("answer %+v", a)
	}
	if got, _ := agent.snapshot(); len(got) != 0 {
		t.Fatalf("the agent received a credential: %+v", got)
	}
}

func TestThreadTurnLimit(t *testing.T) {
	agent := newFakeAgent(t, func(string) string { return "ok" })
	w := newWorld(t, agent, false, func(p *Participant) { p.ThreadTurns = 1 })
	q := w.ask("first?", "", true)
	w.answer(q)
	q2 := w.ask("second?", q.ID, true)
	if a := w.answer(q2); !strings.Contains(a.Body, "at most 1 times in one thread") {
		t.Fatalf("answer %+v", a)
	}
	if got, _ := agent.snapshot(); len(got) != 1 {
		t.Fatalf("agent got %d messages", len(got))
	}
}

func TestUnknownServiceAccountStopsConnector(t *testing.T) {
	b := startServer(t, false)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "token"), "agents.stranger.agent-barcamp")
	cfg := Config{Server: b.url, ServerTokenFile: filepath.Join(dir, "token"), Participants: []Participant{{
		Name: "x", Endpoint: "http://127.0.0.1:1", Repositories: []string{"acme/api"}}}}
	if err := cfg.complete(); err != nil {
		t.Fatal(err)
	}
	err := New(cfg, nil).Run(context.Background())
	if client.CodeOf(err) != "service_unknown" {
		t.Fatalf("got %v", err)
	}
}
