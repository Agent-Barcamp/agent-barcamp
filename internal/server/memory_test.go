package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/blob"
	"github.com/Agent-Barcamp/agent-barcamp/internal/providers"
	"github.com/Agent-Barcamp/agent-barcamp/internal/scan"
	"github.com/Agent-Barcamp/agent-barcamp/internal/summary"
	"github.com/Agent-Barcamp/agent-barcamp/internal/testblob"
)

func turnBody(seq int64, entries ...api.TranscriptEntry) api.UploadTurnRequest {
	return api.UploadTurnRequest{TurnSeq: seq, Entries: entries}
}

func te(key, content string) api.TranscriptEntry {
	return api.TranscriptEntry{Key: key, At: time.Now().UTC(), Role: "assistant", Content: content,
		Redactions: []api.Redaction{{Rule: "generic-api-key", Count: 1}}}
}

// fresh empties a slice before a response is decoded into it, so that
// omitted fields do not keep values of an earlier response.
func fresh[T any](p *[]T) *[]T {
	*p = nil
	return p
}

func turnsPath(sessionID string) string { return "/api/v1/sessions/" + sessionID + "/turns" }

func turnPath(sessionID string, seq int64) string {
	return fmt.Sprintf("%s/%d", turnsPath(sessionID), seq)
}

func keysOf(t *testing.T, b *blob.S3) []string {
	t.Helper()
	keys, err := b.Keys(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

func TestTurnsUploadReadDelete(t *testing.T) {
	bucket := testblob.New(t)
	r := newClusterWith(t, 1, func(c *Config) { c.S3Threshold = 1000 }, func(d *Deps) { d.Objects = bucket })[0]
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	sess := alice.register("h1", "acme/api", "main").Session
	st, _, _ := alice.stream("")

	alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, 1), turnBody(1, te("a", "small turn")), nil)
	big := turnBody(2, te("b", strings.Repeat("large tool output ", 100)))
	alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, 2), big, nil)
	alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, 2), big, nil)
	keys := keysOf(t, bucket)
	if len(keys) != 1 || !strings.HasPrefix(keys[0], time.Now().UTC().Format("2006-01")+"/"+sess.ID+"/2-") {
		t.Fatalf("objects %v", keys)
	}

	var e api.Error
	if got := alice.do("PUT", turnPath(sess.ID, 3), turnBody(4, te("c", "x")), &e); got != http.StatusBadRequest {
		t.Fatalf("mismatched turn_seq: %d", got)
	}
	alice.must(http.StatusBadRequest, "PUT", turnPath(sess.ID, 3), turnBody(3), nil)
	alice.must(http.StatusBadRequest, "PUT", turnPath(sess.ID, 3), turnBody(3, te("d", "x"), te("d", "y")), nil)
	alice.must(http.StatusNotFound, "PUT", turnsPath(sess.ID)+"/0", turnBody(0, te("c", "x")), nil)
	bob := r.client(t, "dev:bob:acme-devs")
	bob.must(http.StatusForbidden, "PUT", turnPath(sess.ID, 3), turnBody(3, te("c", "x")), nil)

	// Readers of the repository read the turns, and the owner sees who did.
	var turns []api.Turn
	bob.must(http.StatusOK, "GET", turnsPath(sess.ID), nil, fresh(&turns))
	if len(turns) != 2 || turns[1].Entries[0].Content != big.Entries[0].Content || turns[0].Owner.Person != "alice" ||
		turns[0].Redactions[0].Count != 1 || turns[0].ExpiresAt.Sub(turns[0].CreatedAt) != 90*24*time.Hour {
		t.Fatalf("turns %+v", turns)
	}
	r.client(t, "dev:carol").must(http.StatusNotFound, "GET", turnsPath(sess.ID), nil, nil)
	alice.must(http.StatusOK, "GET", turnsPath(sess.ID), nil, fresh(&turns))
	var log []api.AccessLogEntry
	alice.must(http.StatusOK, "GET", "/api/v1/me/access-log", nil, fresh(&log))
	if len(log) != 1 || log[0].Reader.Person != "bob" || log[0].SessionID != sess.ID || log[0].Via != "turns" {
		t.Fatalf("access log %+v", log)
	}
	bob.must(http.StatusOK, "GET", "/api/v1/me/access-log", nil, fresh(&log))
	if len(log) != 0 {
		t.Fatalf("bob's access log %+v", log)
	}

	// Deletion: only the owner or an administrator; objects go after commit.
	bob.must(http.StatusForbidden, "DELETE", turnPath(sess.ID, 2), nil, nil)
	alice.must(http.StatusNoContent, "DELETE", turnPath(sess.ID, 2), nil, nil)
	if ev := st.next(api.EventTurnDeleted); ev.Event.SessionID != sess.ID || ev.Event.TurnSeq != 2 {
		t.Fatalf("event %+v", ev.Event)
	}
	if keys := keysOf(t, bucket); len(keys) != 0 {
		t.Fatalf("object not deleted: %v", keys)
	}
	r.client(t, "dev:root:admins").must(http.StatusNoContent, "DELETE", "/api/v1/sessions/"+sess.ID+"/transcript", nil, nil)
	if ev := st.next(api.EventTurnDeleted); ev.Event.TurnSeq != 0 {
		t.Fatalf("transcript event %+v", ev.Event)
	}
	bob.must(http.StatusOK, "GET", turnsPath(sess.ID), nil, fresh(&turns))
	if len(turns) != 0 {
		t.Fatalf("turns after deletion %+v", turns)
	}

	// Private sessions refuse uploads.
	private := true
	alice.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+sess.ID, api.UpdateSessionRequest{Private: &private}, nil)
	if got := alice.do("PUT", turnPath(sess.ID, 5), turnBody(5, te("e", "x")), &e); got != http.StatusConflict || e.Code != "session_private" {
		t.Fatalf("private upload %d %+v", got, e)
	}
}

func writeFakeScanner(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-scanner")
	script := "#!/bin/sh\ngrep -q FAKE-SECRET && echo '{\"DetectorName\":\"Fake\"}'\nexit 0\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestScannerQuarantinesAndOwnerReleases(t *testing.T) {
	scanner, err := scan.NewCommand(writeFakeScanner(t), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	r := newClusterWith(t, 1, nil, func(d *Deps) { d.Scanner = scanner })[0]
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go r.srv.scanLoop(ctx)

	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	sess := alice.register("h1", "acme/api", "main").Session
	st, _, _ := alice.stream("")
	bob := r.client(t, "dev:bob:acme-devs")

	alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, 1), turnBody(1, te("a", "deploy notes FAKE-SECRET")), nil)
	if ev := st.next(api.EventTurnQuarantined); ev.Event.SessionID != sess.ID || ev.Event.TurnSeq != 1 {
		t.Fatalf("event %+v", ev.Event)
	}
	alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, 2), turnBody(2, te("b", "deploy notes, clean")), nil)
	waitFor(t, func() bool {
		turn, err := r.srv.Store.GetTurn(ctx, sess.ID, 2)
		return err == nil && turn.ScanState == "clean"
	})

	var turns []api.Turn
	bob.must(http.StatusOK, "GET", turnsPath(sess.ID), nil, fresh(&turns))
	if len(turns) != 1 || turns[0].TurnSeq != 2 {
		t.Fatalf("bob sees %+v", turns)
	}
	alice.must(http.StatusOK, "GET", turnsPath(sess.ID), nil, fresh(&turns))
	if len(turns) != 2 || !turns[0].Quarantined || turns[0].QuarantineRules[0] != "Fake" {
		t.Fatalf("alice sees %+v", turns)
	}
	var hits []api.SearchHit
	bob.must(http.StatusOK, "GET", "/api/v1/search?q=deploy", nil, fresh(&hits))
	if len(hits) != 1 || hits[0].TurnSeq != 2 {
		t.Fatalf("search %+v", hits)
	}

	bob.must(http.StatusForbidden, "POST", turnPath(sess.ID, 1)+"/release", nil, nil)
	var e api.Error
	if got := alice.do("POST", turnPath(sess.ID, 2)+"/release", nil, &e); got != http.StatusConflict || e.Code != "not_quarantined" {
		t.Fatalf("release clean turn: %d %+v", got, e)
	}
	alice.must(http.StatusNoContent, "POST", turnPath(sess.ID, 1)+"/release", nil, nil)
	if ev := st.next(api.EventTurnReleased); ev.Event.TurnSeq != 1 {
		t.Fatalf("event %+v", ev.Event)
	}
	bob.must(http.StatusOK, "GET", turnsPath(sess.ID), nil, fresh(&turns))
	if len(turns) != 2 {
		t.Fatalf("released turn hidden: %+v", turns)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 5s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSearchPermissions(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	sess := alice.register("h1", "acme/api", "PROJ-7-fix").Session
	carol := r.client(t, "dev:carol").enrol("laptop")
	secret := carol.register("h2", "secret/vault", "main").Session

	var rooms []api.Room
	alice.must(http.StatusOK, "GET", "/api/v1/rooms", nil, &rooms)
	var repoRoom string
	for _, room := range rooms {
		if room.Kind == api.RoomRepo {
			repoRoom = room.ID
		}
	}
	alice.post(api.PostMessageRequest{SessionID: sess.ID, RoomID: repoRoom, Kind: api.KindNote, Body: "rotating the ingress certificate"})
	alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, 1), turnBody(1, te("a", "renewed the ingress certificate with the new issuer")), nil)
	carol.must(http.StatusNoContent, "PUT", turnPath(secret.ID, 1), turnBody(1, te("a", "vault ingress certificate")), nil)

	bob := r.client(t, "dev:bob:acme-devs")
	var hits []api.SearchHit
	bob.must(http.StatusOK, "GET", "/api/v1/search?q="+url.QueryEscape(`ingress certificate`), nil, fresh(&hits))
	if len(hits) != 2 {
		t.Fatalf("bob's hits %+v", hits)
	}
	for _, h := range hits {
		if !h.PeerContent || h.Repo != "acme/api" || h.Owner.Person != "alice" || !strings.Contains(h.Snippet, "**ingress**") {
			t.Fatalf("hit %+v", h)
		}
	}
	var log []api.AccessLogEntry
	alice.must(http.StatusOK, "GET", "/api/v1/me/access-log", nil, fresh(&log))
	if len(log) != 1 || log[0].Via != "search" || log[0].Reader.Person != "bob" {
		t.Fatalf("search not logged: %+v", log)
	}

	alice.must(http.StatusOK, "GET", "/api/v1/search?q=certificate", nil, fresh(&hits))
	if len(hits) != 2 || hits[0].PeerContent {
		t.Fatalf("own hits %+v", hits)
	}
	r.client(t, "dev:carol").must(http.StatusOK, "GET", "/api/v1/search?q=certificate", nil, fresh(&hits))
	if len(hits) != 1 || hits[0].SessionID != secret.ID {
		t.Fatalf("carol's hits %+v", hits)
	}
	bob.must(http.StatusOK, "GET", "/api/v1/search?q=certificate&ticket=PROJ-7&harness=claude-code", nil, fresh(&hits))
	if len(hits) != 2 {
		t.Fatalf("filtered %+v", hits)
	}
	bob.must(http.StatusOK, "GET", "/api/v1/search?q=certificate&person=carol", nil, fresh(&hits))
	if len(hits) != 0 {
		t.Fatalf("person filter %+v", hits)
	}
	future := url.QueryEscape(time.Now().Add(time.Hour).Format(time.RFC3339))
	bob.must(http.StatusOK, "GET", "/api/v1/search?q=certificate&since="+future, nil, fresh(&hits))
	if len(hits) != 0 {
		t.Fatalf("since filter %+v", hits)
	}
	bob.must(http.StatusOK, "GET", "/api/v1/search?q=certificate&limit=1", nil, fresh(&hits))
	if len(hits) != 1 {
		t.Fatalf("limit %+v", hits)
	}
	bob.must(http.StatusBadRequest, "GET", "/api/v1/search", nil, nil)
	bob.must(http.StatusBadRequest, "GET", "/api/v1/search?q=x&since=yesterday", nil, nil)
	bob.must(http.StatusBadRequest, "GET", "/api/v1/search?q=x&limit=1000", nil, nil)
}

// countingAccess counts the access provider's CanRead calls per person and
// repository.
type countingAccess struct {
	providers.AccessProvider
	mu    sync.Mutex
	calls map[string]int
}

func (c *countingAccess) CanRead(ctx context.Context, s providers.Subject, repo string) (bool, error) {
	c.mu.Lock()
	c.calls[s.Person+" "+repo]++
	c.mu.Unlock()
	return c.AccessProvider.CanRead(ctx, s, repo)
}

func (c *countingAccess) count(person, repo string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[person+" "+repo]
}

// TestSearchSkipsUnreadableRepositories checks that search returns every
// readable hit even when more unreadable candidates than the scan limit
// rank above them, never returns an unreadable one, keeps the ranking, and
// asks the access provider once per repository.
func TestSearchSkipsUnreadableRepositories(t *testing.T) {
	var access *countingAccess
	r := newClusterWith(t, 1, nil, func(d *Deps) {
		access = &countingAccess{AccessProvider: d.Access, calls: map[string]int{}}
		d.Access = access
	})[0]
	r.srv.searchPage, r.srv.searchScan = 5, 15
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	open := alice.register("h1", "acme/api", "main").Session
	carol := r.client(t, "dev:carol").enrol("laptop")
	vault := carol.register("h2", "secret/vault", "main").Session
	keys := carol.register("h3", "secret/keys", "main").Session
	for seq := int64(1); seq <= 3; seq++ {
		alice.must(http.StatusNoContent, "PUT", turnPath(open.ID, seq), turnBody(seq, te("a", "rotating the signing key")), nil)
	}
	// Newer, so they rank above alice's turns: more than the scan limit.
	for seq := int64(1); seq <= 20; seq++ {
		carol.must(http.StatusNoContent, "PUT", turnPath(vault.ID, seq), turnBody(seq, te("a", "rotating the signing key")), nil)
		carol.must(http.StatusNoContent, "PUT", turnPath(keys.ID, seq), turnBody(seq, te("a", "rotating the signing key")), nil)
	}

	bob := r.client(t, "dev:bob:acme-devs")
	var hits []api.SearchHit
	bob.must(http.StatusOK, "GET", "/api/v1/search?q="+url.QueryEscape("signing key"), nil, fresh(&hits))
	// one session shows two turn hits, the second counting the third
	if len(hits) != 2 || hits[1].MoreInSession != 1 {
		t.Fatalf("bob's hits %+v", hits)
	}
	for i, h := range hits {
		if h.SessionID != open.ID || h.Repo != "acme/api" || h.TurnSeq != int64(3-i) || !strings.Contains(h.Snippet, "**signing**") {
			t.Fatalf("hit %d %+v", i, h)
		}
	}
	for _, repo := range []string{"secret/vault", "secret/keys", "acme/api"} {
		if n := access.count("bob", repo); n != 1 {
			t.Fatalf("CanRead(bob, %s) asked %d times", repo, n)
		}
	}

	// Carol pages through her own turns in ranking order.
	var page []api.SearchHit
	carol.must(http.StatusOK, "GET", "/api/v1/search?q="+url.QueryEscape("signing key")+"&limit=8", nil, fresh(&page))
	// two turn hits per session: her two sessions fill the scan limit
	if len(page) != 4 {
		t.Fatalf("carol's hits %+v", page)
	}
	for i := 1; i < len(page); i++ {
		if page[i].At.After(page[i-1].At) {
			t.Fatalf("hits out of order: %+v", page)
		}
	}

	// Room listing asks once per repository and hides unreadable rooms.
	var rooms []api.Room
	bob.must(http.StatusOK, "GET", "/api/v1/rooms", nil, &rooms)
	for _, room := range rooms {
		if strings.HasPrefix(room.Key, "secret/") {
			t.Fatalf("bob lists %+v", room)
		}
	}
	for _, repo := range []string{"secret/vault", "secret/keys"} {
		if n := access.count("bob", repo); n != 2 {
			t.Fatalf("CanRead(bob, %s) asked %d times after listing rooms", repo, n)
		}
	}
}

// TestOperatorsReadTranscriptsOnlyByRepository checks the permission rule
// for transcripts: the operators group grants no repository access, only
// the transcripts of sessions without a repository.
func TestOperatorsReadTranscriptsOnlyByRepository(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	inRepo := alice.register("h1", "acme/api", "main").Session
	noRepo := alice.register("h2", "", "main").Session
	alice.must(http.StatusNoContent, "PUT", turnPath(inRepo.ID, 1), turnBody(1, te("a", "rotated the payroll keys")), nil)
	alice.must(http.StatusNoContent, "PUT", turnPath(noRepo.ID, 1), turnBody(1, te("a", "payroll scratch notes")), nil)
	if _, err := r.pool.Exec(context.Background(), `INSERT INTO summaries (session_id, person, state, text, repos)
		VALUES ($1, 'alice', 'done', 'payroll summary', '{acme/api}')`, inRepo.ID); err != nil {
		t.Fatal(err)
	}

	ops := r.client(t, "dev:ops-person:ops")
	var turns []api.Turn
	ops.must(http.StatusOK, "GET", turnsPath(inRepo.ID), nil, fresh(&turns))
	if len(turns) != 0 {
		t.Fatalf("operator reads turns in a repository %+v", turns)
	}
	ops.must(http.StatusNotFound, "GET", "/api/v1/sessions/"+inRepo.ID+"/summary", nil, nil)
	ops.must(http.StatusOK, "GET", turnsPath(noRepo.ID), nil, fresh(&turns))
	if len(turns) != 1 {
		t.Fatalf("operator turns of a session without repository %+v", turns)
	}
	var hits []api.SearchHit
	ops.must(http.StatusOK, "GET", "/api/v1/search?q=payroll", nil, fresh(&hits))
	if len(hits) != 1 || hits[0].SessionID != noRepo.ID {
		t.Fatalf("operator search %+v", hits)
	}
	// Session metadata stays readable to operators, as the chat server uses it.
	ops.must(http.StatusOK, "GET", "/api/v1/sessions/"+inRepo.ID, nil, nil)

	// Readers of the repository see the session's turn and summary, but not
	// the transcript of a session without a repository.
	bob := r.client(t, "dev:bob:acme-devs")
	bob.must(http.StatusOK, "GET", "/api/v1/search?q=payroll", nil, fresh(&hits))
	if len(hits) != 2 || hits[0].SessionID != inRepo.ID || hits[1].SessionID != inRepo.ID {
		t.Fatalf("repository reader search %+v", hits)
	}
	bob.must(http.StatusNotFound, "GET", turnsPath(noRepo.ID), nil, nil)
}

func TestSummaries(t *testing.T) {
	var calls int
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"Moved the queue to the new broker."}}],"usage":{"total_tokens":42}}`))
	}))
	t.Cleanup(llm.Close)
	sum, err := summary.NewOpenAI(summary.OpenAIConfig{BaseURL: llm.URL, Model: "small"})
	if err != nil {
		t.Fatal(err)
	}
	r := newClusterWith(t, 1, func(c *Config) { c.SummarizerDailyTokens = 40 }, func(d *Deps) { d.Summarizer = sum })[0]
	ctx := context.Background()
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	s1 := alice.register("h1", "acme/api", "main").Session
	s2 := alice.register("h2", "acme/api", "main").Session
	for _, s := range []api.Session{s1, s2} {
		alice.must(http.StatusNoContent, "PUT", turnPath(s.ID, 1), turnBody(1, te("a", "queue work")), nil)
	}
	if more, err := r.srv.summarizeOnce(ctx); more || err != nil {
		t.Fatalf("summarized a running session: %v %v", more, err)
	}
	for _, s := range []api.Session{s1, s2} {
		alice.must(http.StatusOK, "POST", "/api/v1/sessions/"+s.ID+"/end", nil, nil)
	}
	if more, err := r.srv.summarizeOnce(ctx); !more || err != nil {
		t.Fatalf("summarize: %v %v", more, err)
	}
	// The first summary used 42 of 40 tokens: the second session waits for tomorrow.
	if more, err := r.srv.summarizeOnce(ctx); more || err != nil || calls != 1 {
		t.Fatalf("budget not applied: %v %v %d", more, err, calls)
	}
	bob := r.client(t, "dev:bob:acme-devs")
	var got api.Summary
	bob.must(http.StatusOK, "GET", "/api/v1/sessions/"+s1.ID+"/summary", nil, &got)
	if got.Text != "Moved the queue to the new broker." || got.Model != "small" {
		t.Fatalf("summary %+v", got)
	}
	bob.must(http.StatusNotFound, "GET", "/api/v1/sessions/"+s2.ID+"/summary", nil, nil)
	var hits []api.SearchHit
	bob.must(http.StatusOK, "GET", "/api/v1/search?q=broker", nil, fresh(&hits))
	if len(hits) != 1 || hits[0].Type != "summary" || hits[0].SessionID != s1.ID {
		t.Fatalf("summary search %+v", hits)
	}

	// Deleting a turn deletes the summary made from it.
	alice.must(http.StatusNoContent, "DELETE", turnPath(s1.ID, 1), nil, nil)
	bob.must(http.StatusNotFound, "GET", "/api/v1/sessions/"+s1.ID+"/summary", nil, nil)
}

func TestPinsRetentionAndObjects(t *testing.T) {
	bucket := testblob.New(t)
	r := newClusterWith(t, 1, func(c *Config) { c.S3Threshold = 0 }, func(d *Deps) { d.Objects = bucket })[0]
	ctx := context.Background()
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	kept := alice.register("h1", "acme/api", "main").Session
	dropped := alice.register("h2", "acme/api", "main").Session
	bob := r.client(t, "dev:bob:acme-devs")
	admin := r.client(t, "dev:root:admins")

	pinPath := "/api/v1/sessions/" + kept.ID + "/pin"
	alice.must(http.StatusBadRequest, "PUT", pinPath, api.PinRequest{}, nil)
	tooLate := time.Now().AddDate(3, 0, 0)
	alice.must(http.StatusBadRequest, "PUT", pinPath, api.PinRequest{Reason: "incident", Until: &tooLate}, nil)
	bob.must(http.StatusForbidden, "PUT", pinPath, api.PinRequest{Reason: "incident"}, nil)
	var pin api.Pin
	alice.must(http.StatusOK, "PUT", pinPath, api.PinRequest{Reason: "incident 42"}, &pin)
	if pin.PinnedBy != "alice" || pin.Until.Before(time.Now().AddDate(1, 11, 0)) {
		t.Fatalf("pin %+v", pin)
	}
	bob.must(http.StatusOK, "GET", pinPath, nil, &pin)
	admin.must(http.StatusOK, "PUT", pinPath, api.PinRequest{Reason: "audit"}, &pin)
	if pin.PinnedBy != "root" {
		t.Fatalf("admin pin %+v", pin)
	}

	// Two turns from four months ago, with bodies in object storage.
	old := time.Now().AddDate(0, -4, 0)
	if err := r.srv.Store.EnsurePartitions(ctx, old, 0); err != nil {
		t.Fatal(err)
	}
	for _, s := range []api.Session{kept, dropped} {
		key := old.UTC().Format("2006-01") + "/" + s.ID + "/1-x.json"
		if err := bucket.Put(ctx, key, []byte(`[]`)); err != nil {
			t.Fatal(err)
		}
		if _, err := r.pool.Exec(ctx, `INSERT INTO turns (session_id, turn_seq, person, created_at, entry_keys, body_key,
			body_size, index_text) VALUES ($1, 1, 'alice', $2, '{a}', $3, 2, '')`, s.ID, old, key); err != nil {
			t.Fatal(err)
		}
	}
	// An upload whose row never committed left a queued object.
	if err := bucket.Put(ctx, "orphan.json", []byte(`[]`)); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.Store.ScheduleObjectDeletion(ctx, "orphan.json", time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	keys := keysOf(t, bucket)
	if len(keys) != 1 || !strings.Contains(keys[0], kept.ID) {
		t.Fatalf("objects after retention %v", keys)
	}
	var turns []api.Turn
	alice.must(http.StatusOK, "GET", turnsPath(kept.ID), nil, fresh(&turns))
	if len(turns) != 1 || !turns[0].ExpiresAt.After(time.Now().AddDate(1, 11, 0)) {
		t.Fatalf("pinned turns %+v", turns)
	}

	bob.must(http.StatusForbidden, "DELETE", pinPath, nil, nil)
	alice.must(http.StatusNoContent, "DELETE", pinPath, nil, nil)
	alice.must(http.StatusNotFound, "DELETE", pinPath, nil, nil)
	if err := r.srv.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if keys := keysOf(t, bucket); len(keys) != 0 {
		t.Fatalf("objects after unpin %v", keys)
	}
}

func TestPurge(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	s1 := alice.register("h1", "acme/api", "main").Session
	s2 := alice.register("h2", "acme/api", "main").Session
	var rooms []api.Room
	alice.must(http.StatusOK, "GET", "/api/v1/rooms", nil, &rooms)
	for _, s := range []api.Session{s1, s2} {
		alice.must(http.StatusNoContent, "PUT", turnPath(s.ID, 1), turnBody(1, te("a", "x")), nil)
		alice.post(api.PostMessageRequest{SessionID: s.ID, RoomID: rooms[0].ID, Kind: api.KindNote, Body: "hello"})
	}
	bob := r.client(t, "dev:bob:acme-devs")
	admin := r.client(t, "dev:root:admins")

	bob.must(http.StatusForbidden, "POST", "/api/v1/admin/purge", api.PurgeRequest{Person: "alice"}, nil)
	bob.must(http.StatusForbidden, "POST", "/api/v1/me/purge", api.PurgeRequest{SessionID: s1.ID}, nil)
	bob.must(http.StatusForbidden, "POST", "/api/v1/me/purge", api.PurgeRequest{Person: "alice"}, nil)
	admin.must(http.StatusBadRequest, "POST", "/api/v1/admin/purge", api.PurgeRequest{}, nil)
	admin.must(http.StatusBadRequest, "POST", "/api/v1/admin/purge", api.PurgeRequest{SessionID: s1.ID, Person: "alice"}, nil)

	var res api.PurgeResponse
	alice.must(http.StatusOK, "POST", "/api/v1/me/purge", api.PurgeRequest{SessionID: s1.ID}, &res)
	if res.Turns != 1 || res.Messages != 1 {
		t.Fatalf("session purge %+v", res)
	}
	past := time.Now().Add(-time.Hour)
	admin.must(http.StatusOK, "POST", "/api/v1/admin/purge", api.PurgeRequest{Person: "alice", Until: &past}, &res)
	if res.Turns != 0 || res.Messages != 0 {
		t.Fatalf("range before the items %+v", res)
	}
	admin.must(http.StatusOK, "POST", "/api/v1/admin/purge", api.PurgeRequest{Person: "alice", Since: &past}, &res)
	if res.Turns != 1 || res.Messages != 1 {
		t.Fatalf("person purge %+v", res)
	}
	var msgs []api.Message
	alice.must(http.StatusOK, "GET", "/api/v1/rooms/"+rooms[0].ID+"/messages", nil, &msgs)
	if len(msgs) != 0 {
		t.Fatalf("messages left %+v", msgs)
	}
}
