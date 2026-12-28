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
	url string
	// turns records transcript uploads when memory is on.
	mu     sync.Mutex
	memory bool
	turns  []api.UploadTurnRequest
}

func startServer(t *testing.T, memory bool) *barcamp {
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
			Rooms: []auth.RoomRef{{Kind: api.RoomRepo, Key: "acme/api"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Config{
		DevAuth: true, GeneralRoom: "general", RoomLimit: 10, OperatorsGroup: "ops", AdminsGroup: "admins",
		TaskIdleClose: 14 * 24 * time.Hour, TaskRetention: 30 * 24 * time.Hour, RepoRetention: 90 * 24 * time.Hour,
		DirectRetention: 30 * 24 * time.Hour, TombstoneRetention: 365 * 24 * time.Hour, MaintenanceInterval: time.Hour,
	}, server.Deps{Store: st, Fanout: fan, Access: access, Tasks: tasks, ServiceAccounts: reviewer, Log: log})
	b := &barcamp{memory: memory}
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

// world is a server, a connector with one participant "helper" in the room
// acme/api, and alice, a person with a session in that room.
type world struct {
	t       *testing.T
	b       *barcamp
	agent   *fakeAgent
	alice   *client.Client
	asker   api.Session
	room    api.Room
	botID   string
	stopped chan error
}

func newWorld(t *testing.T, agent *fakeAgent, memory bool, mod func(*Participant)) *world {
	t.Helper()
	b := startServer(t, memory)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "server-token"), "agents.connector.agent-barcamp\n")
	writeFile(t, filepath.Join(dir, "agent-token"), "agents.connector.kagent\n")
	cfg := Config{
		Server: b.url, ServerTokenFile: filepath.Join(dir, "server-token"), AgentTokenFile: filepath.Join(dir, "agent-token"),
		Participants: []Participant{{Name: "helper", Endpoint: agent.url,
			Rooms: []auth.RoomRef{{Kind: api.RoomRepo, Key: "acme/api"}}, PollInterval: Duration(20 * time.Millisecond)}},
	}
	if mod != nil {
		mod(&cfg.Participants[0])
	}
	if err := cfg.complete(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	w := &world{t: t, b: b, agent: agent, stopped: make(chan error, 1)}
	conn := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	go func() { w.stopped <- conn.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-w.stopped:
			if err != nil {
				t.Errorf("connector: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("connector did not stop")
		}
	})

	enrol := client.New(b.url, "dev:alice:acme-devs")
	ws, err := enrol.EnrolWorkstation(ctx, api.EnrolWorkstationRequest{Name: "laptop"})
	if err != nil {
		t.Fatal(err)
	}
	w.alice = client.New(b.url, ws.Credential)
	res, err := w.alice.RegisterSession(ctx, api.RegisterSessionRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "a1", Repo: "acme/api",
		Attributes: []api.Attribute{}, AutoJoin: []api.RoomRef{{Kind: api.RoomRepo, Key: "acme/api"}}})
	if err != nil {
		t.Fatal(err)
	}
	w.asker, w.room = res.Session, res.Rooms[0]
	w.botID = w.eventually("the agent's session in the room", func() (string, bool) {
		members, err := w.alice.Presence(ctx, w.room.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range members {
			if m.Session.Harness == api.HarnessA2A && m.Session.HarnessSessionID == "helper" {
				return m.Session.ID, true
			}
		}
		return "", false
	})
	return w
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

func (w *world) ask(body, thread string, mention bool) api.Message {
	w.t.Helper()
	req := api.PostMessageRequest{SessionID: w.asker.ID, RoomID: w.room.ID, Kind: api.KindQuestion, Body: body, ThreadID: thread}
	if mention {
		req.Mentions = []string{w.botID}
	}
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
	msgs, err := w.alice.Messages(context.Background(), w.room.ID, 0, 200)
	if err != nil {
		w.t.Fatal(err)
	}
	var out []api.Message
	for _, m := range msgs {
		if m.Author.SessionID == w.botID && m.ThreadID == thread {
			out = append(out, m)
		}
	}
	slices.Reverse(out)
	return out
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
		!strings.Contains(got[0].Text, "who owns the api?") || !strings.Contains(got[0].Text, "repo room acme/api") {
		t.Fatalf("agent received %+v", got)
	}

	// a follow-up in the thread continues the agent's conversation
	q2 := w.ask("and who is on call??", q.ID, true)
	w.answer(q2)
	got, _ = agent.snapshot()
	if len(got) != 2 || got[1].ContextID != "ctx-1" || got[1].MessageID == got[0].MessageID {
		t.Fatalf("follow-up %+v", got)
	}

	// without a mention the default trigger stays quiet
	w.ask("anyone?", "", false)
	time.Sleep(300 * time.Millisecond)
	if got, _ = agent.snapshot(); len(got) != 2 {
		t.Fatalf("unmentioned question reached the agent: %+v", got)
	}

	// each turn is recorded as a transcript turn
	w.b.mu.Lock()
	turns := slices.Clone(w.b.turns)
	w.b.mu.Unlock()
	if len(turns) != 2 || turns[0].TurnSeq != q.Seq || len(turns[0].Entries) != 2 ||
		turns[0].Entries[0].Content != "who owns the api?" || turns[0].Entries[1].Content != "answer #1" {
		t.Fatalf("transcripts %+v", turns)
	}
}

func TestQuestionTrigger(t *testing.T) {
	agent := newFakeAgent(t, func(string) string { return "on it" })
	w := newWorld(t, agent, false, func(p *Participant) { p.Triggers = []string{TriggerQuestion} })
	q := w.ask("does anyone know the api owner?", "", false)
	if a := w.answer(q); a.Body != "on it" {
		t.Fatalf("answer %+v", a)
	}
}

// A question that needs a person's decision is not the agent's to answer.
func TestNeedsDecisionNotForwarded(t *testing.T) {
	agent := newFakeAgent(t, func(string) string { return "yes, go" })
	w := newWorld(t, agent, false, nil)
	if _, err := w.alice.PostMessage(context.Background(), api.PostMessageRequest{SessionID: w.asker.ID, RoomID: w.room.ID,
		Kind: api.KindQuestion, Body: "may I drop the table?", Mentions: []string{w.botID}, NeedsDecision: true}, ""); err != nil {
		t.Fatal(err)
	}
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
		Name: "x", Endpoint: "http://127.0.0.1:1", Rooms: []auth.RoomRef{{Kind: api.RoomRepo, Key: "acme/api"}}}}}
	if err := cfg.complete(); err != nil {
		t.Fatal(err)
	}
	err := New(cfg, nil).Run(context.Background())
	if client.CodeOf(err) != "service_unknown" {
		t.Fatalf("got %v", err)
	}
}
