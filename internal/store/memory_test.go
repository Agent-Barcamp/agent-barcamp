package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/textsearch"
)

// memBodies keeps bodies of at least threshold bytes in a map.
type memBodies struct {
	mu        sync.Mutex
	threshold int
	objects   map[string][]byte
	n         int
}

func (b *memBodies) Save(_ context.Context, month time.Time, sessionID string, turnSeq int64, data []byte) (string, error) {
	if len(data) < b.threshold {
		return "", nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.n++
	key := fmt.Sprintf("%s/%s/%d-%d.json", month.Format("2006-01"), sessionID, turnSeq, b.n)
	b.objects[key] = data
	return key, nil
}

func (b *memBodies) Load(_ context.Context, key string) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	data, ok := b.objects[key]
	if !ok {
		return nil, errors.New("no such object")
	}
	return data, nil
}

func entry(key, content string) api.TranscriptEntry {
	return api.TranscriptEntry{Key: key, At: time.Now().UTC().Truncate(time.Millisecond), Role: "user", Content: content,
		Redactions: []api.Redaction{{Rule: "token", Count: 1}}}
}

func eventTypes(t *testing.T, s *Store, w Workstation) []string {
	t.Helper()
	evs, err := s.EventsFor(context.Background(), w.ID, 0, 1<<62, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		if e.Type != api.EventPresenceChanged {
			out = append(out, fmt.Sprintf("%s:%d", e.Type, e.TurnSeq))
		}
	}
	return out
}

func TestUpsertTurnIdempotentAndMerging(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	w := mustWorkstation(t, s, "alice", "a")
	sess := mustSession(t, s, w, "h", "acme/api")
	bodies := &memBodies{threshold: 200, objects: map[string][]byte{}}

	up := TurnUpload{SessionID: sess.ID, TurnSeq: 1, Entries: []api.TranscriptEntry{entry("u1", "hello world")}, Scan: true}
	turn, changed, err := s.UpsertTurn(ctx, up, bodies)
	if err != nil || !changed || turn.ScanState != ScanPending || turn.BodyKey != "" {
		t.Fatalf("first upload %+v %v %v", turn, changed, err)
	}
	if _, changed, err := s.UpsertTurn(ctx, up, bodies); err != nil || changed {
		t.Fatalf("retry changed %v %v", changed, err)
	}

	// New entries are appended; the larger body moves to object storage.
	up.Entries = append(up.Entries, entry("u2", strings.Repeat("long output ", 30)))
	turn, changed, err = s.UpsertTurn(ctx, up, bodies)
	if err != nil || !changed || turn.BodyKey == "" || !strings.HasPrefix(turn.BodyKey, time.Now().UTC().Format("2006-01")+"/") {
		t.Fatalf("merge %+v %v %v", turn, changed, err)
	}
	entries, err := turn.Entries(ctx, bodies)
	if err != nil || len(entries) != 2 || entries[0].Key != "u1" || entries[1].Key != "u2" {
		t.Fatalf("entries %+v %v", entries, err)
	}
	if len(turn.Redactions) != 1 || turn.Redactions[0].Count != 2 {
		t.Fatalf("redactions %+v", turn.Redactions)
	}
	firstKey := turn.BodyKey

	// A third entry writes a new object and queues the old one.
	up.Entries = append(up.Entries, entry("u3", "more"))
	turn, _, err = s.UpsertTurn(ctx, up, bodies)
	if err != nil || turn.BodyKey == firstKey {
		t.Fatalf("second merge %+v %v", turn, err)
	}
	due, _ := s.DueObjectDeletions(ctx, 10)
	if !slices.Equal(due, []string{firstKey}) {
		t.Fatalf("due deletions %v, want the replaced object", due)
	}

	// Private sessions refuse uploads.
	private := true
	if _, err := s.UpdateSession(ctx, sess.ID, SessionUpdate{Private: &private}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.UpsertTurn(ctx, TurnUpload{SessionID: sess.ID, TurnSeq: 2, Entries: up.Entries}, bodies); !errors.Is(err, ErrSessionPrivate) {
		t.Fatalf("private upload: %v", err)
	}
}

func TestDeleteTurnsAndEvents(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	w := mustWorkstation(t, s, "alice", "a")
	other := mustWorkstation(t, s, "bob", "b")
	sess := mustSession(t, s, w, "h", "acme/api")
	room, _ := s.EnsureRoom(ctx, api.RoomRepo, "acme/api", "")
	bobSess := mustSession(t, s, other, "hb", "acme/api")
	for _, x := range []Session{sess, bobSess} {
		if err := s.Join(ctx, room, x, 10); err != nil {
			t.Fatal(err)
		}
	}
	// Turns 2 and 3 go to object storage.
	bodies := &memBodies{threshold: 170, objects: map[string][]byte{}}
	for seq := int64(1); seq <= 3; seq++ {
		if _, _, err := s.UpsertTurn(ctx, TurnUpload{SessionID: sess.ID, TurnSeq: seq,
			Entries: []api.TranscriptEntry{entry(fmt.Sprint(seq), strings.Repeat("x", int(seq)*40))}}, bodies); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO summaries (session_id, person, state, text) VALUES ($1, 'alice', 'done', 'sum')`, sess.ID); err != nil {
		t.Fatal(err)
	}

	d, err := s.DeleteTurns(ctx, TurnFilter{SessionID: sess.ID, TurnSeq: 2}, "alice")
	if err != nil || d.Turns != 1 || d.Summaries != 1 || len(d.Keys) != 1 {
		t.Fatalf("delete one %+v %v", d, err)
	}
	if _, err := s.GetTurn(ctx, sess.ID, 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("turn still there: %v", err)
	}
	d, err = s.DeleteTurns(ctx, TurnFilter{SessionID: sess.ID}, "alice")
	if err != nil || d.Turns != 2 || len(d.Keys) != 1 {
		t.Fatalf("delete all %+v %v", d, err)
	}
	var tombstones int
	_ = s.pool.QueryRow(ctx, `SELECT count(*) FROM tombstones WHERE item_type = 'turn' AND owner = 'alice'`).Scan(&tombstones)
	if tombstones != 3 {
		t.Fatalf("%d tombstones", tombstones)
	}
	if got := eventTypes(t, s, w); !slices.Equal(got, []string{"turn.deleted:2", "turn.deleted:0"}) {
		t.Fatalf("owner events %v", got)
	}
	// Turn events concern the owner only, not workstations sharing a room.
	if got := eventTypes(t, s, other); len(got) != 0 {
		t.Fatalf("other workstation got %v", got)
	}
	due, _ := s.DueObjectDeletions(ctx, 10)
	if len(due) != 2 {
		t.Fatalf("due %v", due)
	}
}

func TestScanQuarantineRelease(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	w := mustWorkstation(t, s, "alice", "a")
	sess := mustSession(t, s, w, "h", "acme/api")
	up := TurnUpload{SessionID: sess.ID, TurnSeq: 1, Entries: []api.TranscriptEntry{entry("a", "leaked")}, Scan: true}
	if _, _, err := s.UpsertTurn(ctx, up, nil); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := s.ClaimScan(ctx, time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim %v %v", ok, err)
	}
	if _, ok, _ := s.ClaimScan(ctx, time.Minute); ok {
		t.Fatal("claimed twice")
	}

	// A new upload while scanning invalidates the claim.
	up.Entries = append(up.Entries, entry("b", "more"))
	if _, _, err := s.UpsertTurn(ctx, up, nil); err != nil {
		t.Fatal(err)
	}
	if q, err := s.FinishScan(ctx, claimed, []string{"Stale"}); err != nil || q {
		t.Fatalf("stale finish %v %v", q, err)
	}
	claimed, ok, _ = s.ClaimScan(ctx, time.Minute)
	if !ok {
		t.Fatal("re-uploaded turn not pending")
	}
	if q, err := s.FinishScan(ctx, claimed, []string{"AWS"}); err != nil || !q {
		t.Fatalf("finish %v %v", q, err)
	}
	turn, _ := s.GetTurn(ctx, sess.ID, 1)
	if !turn.Quarantined || !slices.Equal(turn.QuarantineRules, []string{"AWS"}) {
		t.Fatalf("turn %+v", turn)
	}
	if hits, _ := s.SearchCandidates(ctx, SearchQuery{TSQuery: tsq("leaked")}, 10); len(hits) != 0 {
		t.Fatalf("quarantined turn found: %+v", hits)
	}
	if err := s.ReleaseTurn(ctx, sess.ID, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseTurn(ctx, sess.ID, 1); !errors.Is(err, ErrNotQuarantined) {
		t.Fatalf("second release: %v", err)
	}
	if hits, _ := s.SearchCandidates(ctx, SearchQuery{TSQuery: tsq("leaked")}, 10); len(hits) != 1 {
		t.Fatalf("released turn not found: %+v", hits)
	}
	if got := eventTypes(t, s, w); !slices.Equal(got, []string{"turn.quarantined:1", "inbox.changed:0", "turn.released:1", "inbox.changed:0"}) {
		t.Fatalf("events %v", got)
	}
}

func TestSummaryClaims(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	w := mustWorkstation(t, s, "alice", "a")
	sess := mustSession(t, s, w, "h", "acme/api")
	if _, _, err := s.UpsertTurn(ctx, TurnUpload{SessionID: sess.ID, TurnSeq: 1,
		Entries: []api.TranscriptEntry{entry("a", "text")}}, nil); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if _, ok, _ := s.ClaimSummary(ctx, time.Now().Add(-time.Hour), time.Now().Add(-time.Hour), time.Minute, 3); ok {
		t.Fatal("claimed a running session")
	}
	got, ok, err := s.ClaimSummary(ctx, later, later, time.Minute, 3)
	if err != nil || !ok || got.ID != sess.ID {
		t.Fatalf("claim %v %v %v", got.ID, ok, err)
	}
	if _, ok, _ := s.ClaimSummary(ctx, later, later, time.Minute, 3); ok {
		t.Fatal("claimed twice")
	}
	if err := s.FailSummary(ctx, sess.ID, -time.Second); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.ClaimSummary(ctx, later, later, time.Minute, 3); !ok {
		t.Fatal("failed summary not retried")
	}
	if err := s.FinishSummary(ctx, sess.ID, "the summary", "m"); err != nil {
		t.Fatal(err)
	}
	sum, err := s.GetSummary(ctx, sess.ID)
	if err != nil || sum.Text != "the summary" {
		t.Fatalf("summary %+v %v", sum, err)
	}
	if _, ok, _ := s.ClaimSummary(ctx, later, later, time.Minute, 3); ok {
		t.Fatal("claimed a summarized session")
	}
	if err := s.AddSummarizerTokens(ctx, time.Now(), 10); err != nil {
		t.Fatal(err)
	}
	_ = s.AddSummarizerTokens(ctx, time.Now(), 5)
	if n, _ := s.SummarizerTokens(ctx, time.Now()); n != 15 {
		t.Fatalf("tokens %d", n)
	}
}

func TestMemoryRetentionAndPins(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	old := time.Now().AddDate(0, -4, 0)
	if err := s.EnsurePartitions(ctx, old, 0); err != nil {
		t.Fatal(err)
	}
	w := mustWorkstation(t, s, "alice", "a")
	keep := mustSession(t, s, w, "keep", "acme/api")
	drop := mustSession(t, s, w, "drop", "acme/api")
	for _, sess := range []Session{keep, drop} {
		if _, err := s.pool.Exec(ctx, `INSERT INTO turns (session_id, turn_seq, person, created_at, entry_keys, body_key,
			body_size, index_text) VALUES ($1, 1, 'alice', $2, '{a}', $3, 1, 'old')`, sess.ID, old, "old/"+sess.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.pool.Exec(ctx, `INSERT INTO summaries (session_id, person, state, text, created_at)
			VALUES ($1, 'alice', 'done', 'old', $2)`, sess.ID, old.AddDate(-1, 0, 0)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SetPin(ctx, keep.ID, "incident", "alice", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if p, err := s.GetPin(ctx, keep.ID); err != nil || p.Reason != "incident" {
		t.Fatalf("pin %+v %v", p, err)
	}
	n, err := s.DeleteExpiredTurns(ctx, time.Now().AddDate(0, 0, -90))
	if err != nil || n != 1 {
		t.Fatalf("expired turns %d %v", n, err)
	}
	due, _ := s.DueObjectDeletions(ctx, 10)
	if !slices.Equal(due, []string{"old/" + drop.ID}) {
		t.Fatalf("due %v", due)
	}
	if n, err := s.DeleteExpiredSummaries(ctx, time.Now().AddDate(0, 0, -365)); err != nil || n != 1 {
		t.Fatalf("expired summaries %d %v", n, err)
	}
	dropped, _ := s.DropEmptyPartitions(ctx, time.Now())
	if slices.Contains(dropped, partitionName("turns", monthStart(old))) {
		t.Fatal("dropped the partition holding a pinned turn")
	}

	if err := s.LogAccess(ctx, api.Principal{Person: "bob"}, "turns", map[string]string{keep.ID: "alice"}); err != nil {
		t.Fatal(err)
	}
	log, err := s.AccessLog(ctx, "alice", time.Time{}, 10)
	if err != nil || len(log) != 1 || log[0].Reader.Person != "bob" || log[0].SessionID != keep.ID {
		t.Fatalf("access log %+v %v", log, err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE access_log SET at = now() - interval '400 days'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE pins SET until = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if err := s.PruneMemory(ctx, 365*24*time.Hour, 90*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if log, _ := s.AccessLog(ctx, "alice", time.Time{}, 10); len(log) != 0 {
		t.Fatalf("access log not pruned: %+v", log)
	}
	if _, err := s.GetPin(ctx, keep.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ended pin: %v", err)
	}
	if n, _ := s.DeleteExpiredTurns(ctx, time.Now().AddDate(0, 0, -90)); n != 1 {
		t.Fatal("unpinned turn not expired")
	}
	dropped, _ = s.DropEmptyPartitions(ctx, time.Now())
	if !slices.Contains(dropped, partitionName("turns", monthStart(old))) {
		t.Fatalf("empty turn partition not dropped: %v", dropped)
	}
}

func TestSearchCandidatesAndSnippets(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	w := mustWorkstation(t, s, "alice", "a")
	sess := mustSession(t, s, w, "h", "acme/api")
	room, _ := s.EnsureRoom(ctx, api.RoomRepo, "acme/api", "")
	none := func(Room, []Session, Message) []api.Delivery { return nil }
	msg, _, err := s.PostMessage(ctx, NewMessage{RoomID: room.ID, Author: api.Principal{Person: "alice", SessionID: sess.ID},
		Kind: api.KindNote, Body: "the migration of the billing database", ExpiresAt: time.Now().Add(time.Hour)}, none)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.UpsertTurn(ctx, TurnUpload{SessionID: sess.ID, TurnSeq: 7,
		Entries: []api.TranscriptEntry{entry("a", "we changed the billing migration script")}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO summaries (session_id, person, state, text) VALUES ($1, 'alice', 'done', 'billing work')`, sess.ID); err != nil {
		t.Fatal(err)
	}
	c, err := s.SearchCandidates(ctx, SearchQuery{TSQuery: tsq("billing migration")}, 10)
	if err != nil || len(c) != 2 {
		t.Fatalf("candidates %+v %v", c, err)
	}
	types := []string{c[0].Type, c[1].Type}
	slices.Sort(types)
	if !slices.Equal(types, []string{"message", "turn"}) {
		t.Fatalf("types %v", types)
	}
	for _, x := range c {
		if x.Repo != "acme/api" || x.Owner.Person != "alice" {
			t.Fatalf("candidate %+v", x)
		}
		if x.Type == "message" && (x.ID != msg.ID || x.Room.Kind != api.RoomRepo) {
			t.Fatalf("message candidate %+v", x)
		}
		if x.Type == "turn" && x.TurnSeq != 7 {
			t.Fatalf("turn candidate %+v", x)
		}
	}
	if c, _ := s.SearchCandidates(ctx, SearchQuery{TSQuery: tsq("billing -migration")}, 10); len(c) != 1 || c[0].Type != "summary" {
		t.Fatalf("exclusion %+v", c)
	}
	if c, _ := s.SearchCandidates(ctx, SearchQuery{TSQuery: tsq("billing"), Repo: "acme/other"}, 10); len(c) != 0 {
		t.Fatalf("repo filter %+v", c)
	}
	if c, _ := s.SearchCandidates(ctx, SearchQuery{TSQuery: tsq("billing"), Person: "bob"}, 10); len(c) != 0 {
		t.Fatalf("person filter %+v", c)
	}
	future := time.Now().Add(time.Hour)
	if c, _ := s.SearchCandidates(ctx, SearchQuery{TSQuery: tsq("billing"), Since: &future}, 10); len(c) != 0 {
		t.Fatalf("since filter %+v", c)
	}
	attrs := []api.Attribute{{Name: "ticket", Value: "PROJ-1", Visibility: api.VisibleToReaders}}
	if _, err := s.UpdateSession(ctx, sess.ID, SessionUpdate{Attributes: &attrs}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PostMessage(ctx, NewMessage{RoomID: room.ID, Author: api.Principal{Person: "alice"},
		Kind: api.KindNote, Body: "billing by hand", ExpiresAt: time.Now().Add(time.Hour)}, none); err != nil {
		t.Fatal(err)
	}
	ticket := func(v string) []api.AttributeFilter { return []api.AttributeFilter{{Name: "ticket", Value: v}} }
	if c, _ := s.SearchCandidates(ctx, SearchQuery{TSQuery: tsq("billing"), Attributes: ticket("PROJ-1")}, 10); len(c) != 3 {
		t.Fatalf("attribute filter %+v", c)
	}
	if c, _ := s.SearchCandidates(ctx, SearchQuery{TSQuery: tsq("billing"), Attributes: ticket("PROJ-2")}, 10); len(c) != 0 {
		t.Fatalf("other attribute value %+v", c)
	}
	hits := []api.SearchHit{c[0].SearchHit, c[1].SearchHit}
	if err := s.Snippets(ctx, textsearch.Parse("billing"), hits); err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if !strings.Contains(h.Snippet, "**billing**") {
			t.Fatalf("snippet %q", h.Snippet)
		}
	}
}

// TestSearchCandidatesCursorAndSkip checks that paging with After visits
// every candidate once in ranking order, and that SkipRepos drops the
// candidates of unreadable repositories except the caller's own.
func TestSearchCandidatesCursorAndSkip(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	alice := mustWorkstation(t, s, "alice", "a")
	carol := mustWorkstation(t, s, "carol", "c")
	open := mustSession(t, s, alice, "h1", "acme/api")
	own := mustSession(t, s, alice, "h2", "secret/vault")
	secret := mustSession(t, s, carol, "h3", "secret/vault")
	upload := func(sess Session, n int) {
		for i := range n {
			if _, _, err := s.UpsertTurn(ctx, TurnUpload{SessionID: sess.ID, TurnSeq: int64(i + 1),
				Entries: []api.TranscriptEntry{entry("a", "rotating the signing key")}}, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	upload(open, 3)
	upload(own, 2)
	upload(secret, 7)
	room, _ := s.EnsureRoom(ctx, api.RoomRepo, "secret/vault", "")
	none := func(Room, []Session, Message) []api.Delivery { return nil }
	if _, _, err := s.PostMessage(ctx, NewMessage{RoomID: room.ID, Author: api.Principal{Person: "alice", SessionID: own.ID},
		Kind: api.KindNote, Body: "the signing key moved", ExpiresAt: time.Now().Add(time.Hour)}, none); err != nil {
		t.Fatal(err)
	}

	all, err := s.SearchCandidates(ctx, SearchQuery{TSQuery: tsq("signing key")}, 100)
	if err != nil || len(all) != 13 {
		t.Fatalf("all candidates %d %v", len(all), err)
	}
	q := SearchQuery{TSQuery: tsq("signing key")}
	var paged []SearchCandidate
	for {
		page, err := s.SearchCandidates(ctx, q, 4)
		if err != nil {
			t.Fatal(err)
		}
		paged = append(paged, page...)
		if len(page) < 4 {
			break
		}
		q.After = &page[len(page)-1]
	}
	if len(paged) != len(all) {
		t.Fatalf("paged %d of %d candidates", len(paged), len(all))
	}
	for i := range all {
		if paged[i].Type != all[i].Type || paged[i].ID != all[i].ID {
			t.Fatalf("candidate %d: paged %+v, want %+v", i, paged[i], all[i])
		}
	}

	skipped, err := s.SearchCandidates(ctx, SearchQuery{TSQuery: tsq("signing key"), SkipRepos: []string{"secret/vault"},
		Own: []string{"alice"}}, 100)
	if err != nil {
		t.Fatal(err)
	}
	sessions := map[string]int{}
	for _, c := range skipped {
		if c.Type == "message" {
			t.Fatalf("message of a skipped repo room: %+v", c)
		}
		sessions[c.SessionID]++
	}
	if len(skipped) != 5 || sessions[open.ID] != 3 || sessions[own.ID] != 2 {
		t.Fatalf("skipped candidates %v", sessions)
	}
}

// tsq is the to_tsquery text of a query that must match all its words.
func tsq(q string) string { return textsearch.Parse(q).TSQuery(false) }
