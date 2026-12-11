package agent

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
)

// claudeTranscript writes Claude Code records into a transcript file.
type claudeTranscript struct {
	t    *testing.T
	path string
	n    int
}

func (c *claudeTranscript) add(records ...map[string]any) {
	c.t.Helper()
	f, err := os.OpenFile(c.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		c.t.Fatal(err)
	}
	defer f.Close()
	for _, r := range records {
		data, _ := json.Marshal(r)
		if _, err := f.Write(append(data, '\n')); err != nil {
			c.t.Fatal(err)
		}
	}
}

func (c *claudeTranscript) record(typ string, content any) map[string]any {
	c.n++
	return map[string]any{"type": typ, "uuid": fmt.Sprintf("%s-%d", typ, c.n), "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"message": map[string]any{"role": typ, "content": content}}
}

func (c *claudeTranscript) prompt(text string) {
	c.add(c.record("user", text))
}

func (c *claudeTranscript) reply(text string) {
	c.add(c.record("assistant", []map[string]any{{"type": "text", "text": text}}))
}

func (c *claudeTranscript) toolResult(text string) {
	c.add(c.record("user", []map[string]any{{"type": "tool_result", "tool_use_id": "t", "content": text}}))
}

func (c *claudeTranscript) end() {
	c.n++
	c.add(map[string]any{"type": "system", "subtype": "turn_duration", "uuid": fmt.Sprintf("end-%d", c.n), "timestamp": time.Now().UTC().Format(time.RFC3339Nano)})
}

func fakeToken(t *testing.T) string {
	t.Helper()
	const alnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 36)
	for i := range b {
		k, _ := rand.Int(rand.Reader, big.NewInt(int64(len(alnum))))
		b[i] = alnum[k.Int64()]
	}
	return "ghp_" + string(b)
}

type memHelper struct {
	*testHelper
	reg api.RegisterSessionResponse
	tr  *claudeTranscript
}

func startMemHelper(t *testing.T, srv *fake.Server, hold time.Duration, mod func(*Config)) *memHelper {
	t.Helper()
	h := startHelper(t, srv, func(c *Config) {
		c.HoldWindow = hold
		if mod != nil {
			mod(c)
		}
	})
	tr := &claudeTranscript{t: t, path: filepath.Join(h.dir, "m.jsonl")}
	reg := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "m1", TranscriptPath: tr.path, PID: os.Getpid()})
	return &memHelper{testHelper: h, reg: reg, tr: tr}
}

func (h *memHelper) status(t *testing.T) api.MemoryStatus {
	t.Helper()
	var st api.Status
	if err := h.local.Do(context.Background(), "GET", "/v1/status?harness_session_id=m1", nil, &st); err != nil {
		t.Fatal(err)
	}
	return st.Memory
}

func (h *memHelper) turns(t *testing.T) []api.HelperTurn {
	t.Helper()
	var turns []api.HelperTurn
	if err := h.local.Do(context.Background(), "GET", "/v1/turns/m1", nil, &turns); err != nil {
		t.Fatal(err)
	}
	return turns
}

func (h *memHelper) do(t *testing.T, method, path string, body any) {
	t.Helper()
	if err := h.local.Do(context.Background(), method, path, body, nil); err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
}

func (h *memHelper) stop(t *testing.T) { h.do(t, "POST", "/v1/sessions/m1/stop", nil) }

func uploaded(srv *fake.Server, sessionID string) map[int64]string {
	out := map[int64]string{}
	for _, turn := range srv.Turns(sessionID) {
		var parts []string
		for _, e := range turn.Entries {
			parts = append(parts, e.Role+": "+e.Content)
		}
		out[turn.TurnSeq] = strings.Join(parts, "\n")
	}
	return out
}

func TestCaptureHoldThenUpload(t *testing.T) {
	srv := fake.New(t)
	h := startMemHelper(t, srv, 400*time.Millisecond, nil)
	token := fakeToken(t)
	h.tr.prompt("deploy the api")
	h.tr.toolResult("GITHUB_TOKEN=" + token)
	h.tr.reply("Deployed with " + token)
	h.tr.end()
	h.stop(t)

	eventually(t, "the turn in the hold window", func() bool {
		m := h.status(t)
		return m.State == api.MemoryPending && m.PendingTurn == 1 && m.UploadInSeconds == 1 && m.Queued == 1
	})
	turns := h.turns(t)
	if len(turns) != 1 || turns[0].State != api.TurnPending || turns[0].Preview != "deploy the api" {
		t.Fatalf("turns = %+v", turns)
	}
	if len(srv.Uploads()) != 0 {
		t.Fatal("uploaded inside the hold window")
	}
	eventually(t, "the upload", func() bool { return len(srv.Uploads()) == 1 })
	got := srv.Turns(h.reg.Session.ID)
	if len(got) != 1 || got[0].TurnSeq != 1 || len(got[0].Entries) != 3 {
		t.Fatalf("server turns = %+v", got)
	}
	text := uploaded(srv, h.reg.Session.ID)[1]
	if strings.Contains(text, token) || !strings.Contains(text, "user: deploy the api") || strings.Count(text, "[redacted:") != 2 {
		t.Fatalf("uploaded = %q", text)
	}
	if r := got[0].Entries[1].Redactions; len(r) != 1 || r[0].Count != 1 {
		t.Fatalf("redactions = %+v", got[0].Entries[1].Redactions)
	}
	eventually(t, "up to date", func() bool {
		m := h.status(t)
		return m.State == api.MemoryOK && m.LastUpload != nil && m.Queued == 0
	})

	// the next turn gets the next number and only its own entries
	h.tr.prompt("now the docs")
	h.tr.reply("Done.")
	h.tr.end()
	h.stop(t)
	eventually(t, "the second upload", func() bool { return len(srv.Uploads()) == 2 })
	if u := srv.Uploads()[1]; u.TurnSeq != 2 || u.Entries != 2 {
		t.Fatalf("second upload = %+v", u)
	}
}

func TestCaptureSplitPEMAcrossToolResults(t *testing.T) {
	srv := fake.New(t)
	h := startMemHelper(t, srv, time.Millisecond, nil)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	block := strings.TrimSpace(string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
	lines := strings.Split(block, "\n")
	h.tr.prompt("show me the key file in two halves")
	h.tr.toolResult(strings.Join(lines[:len(lines)/2], "\n"))
	h.tr.toolResult(strings.Join(lines[len(lines)/2:], "\n"))
	h.tr.end()
	h.stop(t)
	eventually(t, "the upload", func() bool { return len(srv.Uploads()) == 1 })
	text := uploaded(srv, h.reg.Session.ID)[1]
	for _, l := range lines[1 : len(lines)-1] {
		if strings.Contains(text, l) {
			t.Fatalf("key material uploaded: %q", text)
		}
	}
}

func TestCaptureRetriesWhileOffline(t *testing.T) {
	srv := fake.New(t)
	// retries far enough apart that the failed state holds between two reads
	h := startMemHelper(t, srv, time.Millisecond, func(c *Config) { c.MinBackoff = 500 * time.Millisecond })
	srv.FailUploads(503)
	h.tr.prompt("work offline")
	h.tr.reply("ok")
	h.tr.end()
	h.stop(t)
	eventually(t, "the failed state", func() bool {
		m := h.status(t)
		return m.State == api.MemoryFailed && m.Queued == 1
	})
	if turns := h.turns(t); len(turns) != 1 || turns[0].State != api.TurnFailed {
		t.Fatalf("turns = %+v", turns)
	}
	srv.FailUploads(0)
	eventually(t, "the upload after the server returned", func() bool { return len(srv.Uploads()) == 1 })
	eventually(t, "up to date", func() bool { return h.status(t).State == api.MemoryOK })
}

func TestCaptureMemoryOffWhileServerLacksIt(t *testing.T) {
	srv := fake.New(t)
	h := startMemHelper(t, srv, time.Millisecond, nil)
	srv.FailUploads(501)
	h.tr.prompt("hello")
	h.tr.end()
	h.stop(t)
	eventually(t, "memory off", func() bool { return h.status(t).State == api.MemoryOff })
}

func TestCapturePrivateSession(t *testing.T) {
	srv := fake.New(t)
	h := startMemHelper(t, srv, time.Millisecond, nil)
	h.do(t, "POST", "/v1/sessions/m1/private", api.HelperPrivateRequest{Private: true})
	if m := h.status(t); m.State != api.MemoryPrivate {
		t.Fatalf("status = %+v", m)
	}
	h.tr.prompt("a private prompt")
	h.tr.reply("a private answer")
	h.tr.end()
	h.stop(t)
	// a turn that started while private stays uncaptured after resuming
	h.tr.prompt("still private")
	time.Sleep(100 * time.Millisecond)
	h.do(t, "POST", "/v1/sessions/m1/private", api.HelperPrivateRequest{Private: false})
	h.tr.reply("its answer")
	h.tr.end()
	h.stop(t)
	h.tr.prompt("public again")
	h.tr.reply("captured")
	h.tr.end()
	h.stop(t)
	eventually(t, "the public turn", func() bool { return len(srv.Uploads()) == 1 })
	time.Sleep(50 * time.Millisecond)
	got := uploaded(srv, h.reg.Session.ID)
	if len(got) != 1 || got[1] != "user: public again\nassistant: captured" {
		t.Fatalf("uploaded = %v", got)
	}
}

func TestCaptureHoldAndRelease(t *testing.T) {
	srv := fake.New(t)
	h := startMemHelper(t, srv, 300*time.Millisecond, nil)
	h.tr.prompt("oops, a secret")
	h.tr.end()
	h.stop(t)
	eventually(t, "queued", func() bool { return len(h.turns(t)) == 1 })
	h.do(t, "POST", "/v1/turns/m1/1/hold", nil)
	time.Sleep(500 * time.Millisecond)
	if len(srv.Uploads()) != 0 || h.turns(t)[0].State != api.TurnHeld {
		t.Fatalf("held turn uploaded or changed: %+v", h.turns(t))
	}
	var le *LocalError
	if err := h.local.Do(context.Background(), "POST", "/v1/turns/m1/9/hold", nil, nil); !errors.As(err, &le) || le.Status != 404 {
		t.Fatalf("hold of an unknown turn = %v", err)
	}
	h.do(t, "DELETE", "/v1/turns/m1/1/hold", nil)
	if turns := h.turns(t); turns[0].State != api.TurnPending || turns[0].UploadInSeconds != 1 {
		t.Fatalf("released = %+v", turns)
	}
	eventually(t, "the upload after release", func() bool { return len(srv.Uploads()) == 1 })
	// the server records the upload before the helper reads its answer
	eventually(t, "uploaded", func() bool { return h.turns(t)[0].State == api.TurnUploaded })
	if err := h.local.Do(context.Background(), "POST", "/v1/turns/m1/1/hold", nil, nil); !errors.As(err, &le) || le.Body.Code != "uploaded" {
		t.Fatalf("hold after upload = %v", err)
	}
}

func TestCaptureDeletion(t *testing.T) {
	srv := fake.New(t)
	h := startMemHelper(t, srv, time.Hour, nil)
	ctx := context.Background()
	for i := 1; i <= 3; i++ {
		h.tr.prompt(fmt.Sprintf("turn %d", i))
		h.tr.end()
		h.stop(t)
		eventually(t, "queued", func() bool { return len(h.turns(t)) == i })
	}
	// not uploaded: dropped here, nothing goes to the server
	h.do(t, "DELETE", "/v1/turns/m1/2", nil)
	if turns := h.turns(t); len(turns) != 2 || turns[0].TurnSeq != 1 || turns[1].TurnSeq != 3 {
		t.Fatalf("turns = %+v", turns)
	}
	if len(srv.TurnDeletes()) != 0 {
		t.Fatal("a local turn was deleted on the server")
	}
	// uploaded turns are deleted on the server
	h.agent.mu.Lock()
	for _, turn := range h.agent.mem.sessions["m1"].Turns {
		turn.ReadyAt = time.Now()
	}
	h.agent.mu.Unlock()
	eventually(t, "uploads", func() bool { return len(srv.Uploads()) == 2 })
	eventually(t, "uploaded", func() bool { return h.status(t).Queued == 0 })
	h.do(t, "DELETE", "/v1/turns/m1/1", nil)
	if d := srv.TurnDeletes(); len(d) != 1 || d[0].TurnSeq != 1 || d[0].SessionID != h.reg.Session.ID {
		t.Fatalf("server deletes = %+v", d)
	}
	var le *LocalError
	if err := h.local.Do(ctx, "DELETE", "/v1/turns/m1/1", nil, nil); !errors.As(err, &le) || le.Status != 404 {
		t.Fatalf("second delete = %v", err)
	}
	// delete since a time
	h.tr.prompt("turn 4")
	h.tr.end()
	h.stop(t)
	eventually(t, "queued", func() bool { return len(h.turns(t)) == 2 })
	since := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	h.do(t, "DELETE", "/v1/turns/m1?since="+since, nil)
	if turns := h.turns(t); len(turns) != 0 {
		t.Fatalf("after delete since = %+v", turns)
	}
	if d := srv.TurnDeletes(); len(d) != 2 || d[1].TurnSeq != 3 {
		t.Fatalf("server deletes = %+v", d)
	}
	// the whole transcript
	h.tr.prompt("turn 5")
	h.tr.end()
	h.stop(t)
	eventually(t, "queued", func() bool { return len(h.turns(t)) == 1 })
	h.do(t, "DELETE", "/v1/sessions/m1/transcript", nil)
	if len(h.turns(t)) != 0 || len(srv.TranscriptDeletes()) != 1 {
		t.Fatalf("after transcript delete: %+v %v", h.turns(t), srv.TranscriptDeletes())
	}
}

func TestCaptureServerEvents(t *testing.T) {
	srv := fake.New(t)
	h := startMemHelper(t, srv, time.Millisecond, nil)
	eventually(t, "the event stream", func() bool { return srv.Connects() > 0 })
	for i := 1; i <= 2; i++ {
		h.tr.prompt(fmt.Sprintf("turn %d", i))
		h.tr.end()
		h.stop(t)
		eventually(t, "uploaded", func() bool { return len(srv.Uploads()) == i })
	}
	srv.Quarantine(h.reg.Session.ID, 2)
	eventually(t, "quarantined", func() bool {
		m := h.status(t)
		return m.State == api.MemoryQuarantined && len(m.QuarantinedTurns) == 1 && m.QuarantinedTurns[0] == 2
	})
	if turns := h.turns(t); turns[1].State != api.TurnQuarantined {
		t.Fatalf("turns = %+v", turns)
	}
	srv.DeleteTurn(h.reg.Session.ID, 2)
	eventually(t, "deleted by the server", func() bool { return len(h.turns(t)) == 1 })
	if m := h.status(t); m.State != api.MemoryOK {
		t.Fatalf("status = %+v", m)
	}
	srv.DeleteTurn(h.reg.Session.ID, 0)
	eventually(t, "transcript deleted by the server", func() bool { return len(h.turns(t)) == 0 })
}

func TestCaptureLongTurnCheckpoints(t *testing.T) {
	srv := fake.New(t)
	h := startMemHelper(t, srv, time.Millisecond, func(c *Config) { c.CheckpointInterval = 100 * time.Millisecond })
	h.do(t, "POST", "/v1/sessions/m1/state", api.HelperStateRequest{State: api.StateBusy})
	h.tr.prompt("a long refactoring")
	h.tr.reply("step 1")
	eventually(t, "a checkpoint of the running turn", func() bool { return len(srv.Uploads()) >= 1 })
	h.tr.reply("step 2")
	h.tr.end()
	h.stop(t)
	eventually(t, "the finished turn", func() bool {
		got := uploaded(srv, h.reg.Session.ID)
		return len(got) == 1 && got[1] == "user: a long refactoring\nassistant: step 1\nassistant: step 2"
	})
	// the next prompt is a new turn, not part of the checkpointed one
	h.tr.prompt("next")
	h.tr.end()
	h.stop(t)
	eventually(t, "turn 2", func() bool { return len(uploaded(srv, h.reg.Session.ID)) == 2 })
}

func TestCapturePreCompactCheckpoint(t *testing.T) {
	srv := fake.New(t)
	h := startMemHelper(t, srv, time.Millisecond, nil)
	h.tr.prompt("before compaction")
	h.tr.reply("partial")
	h.do(t, "POST", "/v1/sessions/m1/checkpoint", nil)
	eventually(t, "the checkpoint upload", func() bool { return len(srv.Uploads()) == 1 })
}

func TestSessionEndQueuesAndNextHelperUploads(t *testing.T) {
	srv := fake.New(t)
	h := startMemHelper(t, srv, 700*time.Millisecond, nil)
	h.tr.prompt("last words")
	h.tr.reply("bye")
	h.do(t, "POST", "/v1/sessions/m1/end", nil)
	eventually(t, "queued at the end", func() bool {
		h.agent.mu.Lock()
		defer h.agent.mu.Unlock()
		ms := h.agent.mem.sessions["m1"]
		return ms != nil && len(ms.Turns) == 1
	})
	h.testHelper.stop()
	if len(srv.Uploads()) != 0 {
		t.Fatal("uploaded before the hold window passed")
	}
	// queue files are the user's only
	files, _ := filepath.Glob(filepath.Join(h.paths.State, "memory", "*.json"))
	if len(files) != 1 {
		t.Fatalf("queue files = %v", files)
	}
	if info, err := os.Stat(files[0]); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("queue file mode = %v, %v", info.Mode(), err)
	}
	// the next helper uploads what the last one queued, once its hold
	// window passed
	startHelperAt(t, srv, h.paths, nil)
	eventually(t, "the upload by the next helper", func() bool { return len(srv.Uploads()) == 1 })
	if got := uploaded(srv, h.reg.Session.ID)[1]; got != "user: last words\nassistant: bye" {
		t.Fatalf("uploaded = %q", got)
	}
}

func TestLeftoversCapturedAtStart(t *testing.T) {
	srv := fake.New(t)
	h := startMemHelper(t, srv, time.Millisecond, nil)
	h.tr.prompt("turn 1")
	h.tr.end()
	h.stop(t)
	eventually(t, "turn 1", func() bool { return len(srv.Uploads()) == 1 })
	h.testHelper.stop()
	// the session goes on while no helper runs; its Stop hook is lost
	h.tr.prompt("turn 2 while the helper was down")
	h.tr.end()
	startHelperAt(t, srv, h.paths, func(c *Config) { c.HoldWindow = time.Millisecond })
	// turn 1 may upload again (its final capture replaces a checkpoint), so look for turn 2 rather than an index
	eventually(t, "the leftover", func() bool {
		for _, u := range srv.Uploads() {
			if u.TurnSeq == 2 {
				return true
			}
		}
		return false
	})
}

func TestCaptureCodexRollout(t *testing.T) {
	srv := fake.New(t)
	h := startHelper(t, srv, func(c *Config) { c.HoldWindow = time.Millisecond })
	rollout := filepath.Join(h.dir, "rollout-th9.jsonl")
	reg := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessCodex, HarnessSessionID: "th9", TranscriptPath: rollout, PID: os.Getpid()})
	appendLine(rollout, map[string]any{"ordinal": 1, "type": "event_msg", "payload": map[string]any{"type": "user_message", "message": "run tests"}})
	appendLine(rollout, map[string]any{"ordinal": 2, "type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": "all green"}}}})
	appendLine(rollout, map[string]any{"ordinal": 3, "type": "event_msg", "payload": map[string]any{"type": "task_complete"}})
	if err := h.local.Do(context.Background(), "POST", "/v1/sessions/th9/boundary", api.HelperBoundaryRequest{Event: api.BoundaryStop}, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the upload", func() bool { return len(srv.Uploads()) == 1 })
	got := srv.Turns(reg.Session.ID)
	if len(got) != 1 || len(got[0].Entries) != 2 || got[0].Entries[0].Key != "1" || got[0].Entries[1].Content != "all green" {
		t.Fatalf("turns = %+v", got)
	}
}

func TestQueueAgeWarning(t *testing.T) {
	srv := fake.New(t)
	h := startMemHelper(t, srv, time.Millisecond, func(c *Config) { c.CleanupPeriod = 24 * time.Hour })
	srv.FailUploads(503)
	h.tr.prompt("x")
	h.tr.end()
	h.stop(t)
	eventually(t, "failed", func() bool { return h.status(t).State == api.MemoryFailed })
	h.agent.mu.Lock()
	h.agent.mem.sessions["m1"].Turns[0].QueuedAt = time.Now().Add(-20 * time.Hour)
	h.agent.mu.Unlock()
	if w := h.status(t).Warning; !strings.Contains(w, "deletes local transcripts after 1 days") {
		t.Fatalf("warning = %q", w)
	}
}

// A secret that only shows once a running turn's later records join the
// ones already uploaded at a checkpoint: the server keeps the first content
// of an entry key, so the helper replaces the uploaded turn.
func TestCaptureSecretAcrossACheckpointReplacesTheUpload(t *testing.T) {
	srv := fake.New(t)
	rules := filepath.Join(t.TempDir(), "redact.toml")
	if err := os.WriteFile(rules, []byte("[[rules]]\nid = \"split-secret\"\ndescription = \"test\"\nregex = '''(?s)SPLIT-BEGIN.*?SPLIT-END'''\nkeywords = [\"split-begin\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := startMemHelper(t, srv, time.Millisecond, func(c *Config) { c.RedactRules = rules })
	eventually(t, "the event stream", func() bool { return srv.Connects() > 0 })
	// both records are written before the session is busy: a busy session
	// without a capture yet is captured at once, which could read only the
	// prompt
	h.tr.prompt("print it slowly")
	h.tr.toolResult("SPLIT-BEGIN first half")
	h.do(t, "POST", "/v1/sessions/m1/state", api.HelperStateRequest{State: api.StateBusy})
	h.do(t, "POST", "/v1/sessions/m1/checkpoint", nil)
	eventually(t, "the checkpoint upload", func() bool { return len(srv.Uploads()) == 1 })
	if text := uploaded(srv, h.reg.Session.ID)[1]; !strings.Contains(text, "first half") {
		t.Fatalf("checkpoint = %q", text)
	}
	h.tr.toolResult("second half SPLIT-END")
	h.tr.end()
	h.stop(t)
	eventually(t, "the replaced turn", func() bool {
		text := uploaded(srv, h.reg.Session.ID)[1]
		return strings.Count(text, "[redacted:split-secret]") == 2 && !strings.Contains(text, "half")
	})
	if d := srv.TurnDeletes(); len(d) != 1 || d[0].TurnSeq != 1 {
		t.Fatalf("deletes = %+v", d)
	}
	// the helper's own delete event does not drop the turn
	time.Sleep(100 * time.Millisecond)
	if turns := h.turns(t); len(turns) != 1 || turns[0].State != api.TurnUploaded {
		t.Fatalf("turns = %+v", turns)
	}
}

func TestReleaseQuarantinedTurn(t *testing.T) {
	srv := fake.New(t)
	h := startMemHelper(t, srv, time.Millisecond, nil)
	eventually(t, "the event stream", func() bool { return srv.Connects() > 0 })
	h.tr.prompt("turn 1")
	h.tr.end()
	h.stop(t)
	eventually(t, "uploaded", func() bool { return len(srv.Uploads()) == 1 })
	srv.Quarantine(h.reg.Session.ID, 1)
	eventually(t, "quarantined", func() bool { return h.status(t).State == api.MemoryQuarantined })
	h.do(t, "DELETE", "/v1/turns/m1/1/hold", nil)
	eventually(t, "released", func() bool {
		return h.status(t).State == api.MemoryOK && h.turns(t)[0].State == api.TurnUploaded
	})
}
