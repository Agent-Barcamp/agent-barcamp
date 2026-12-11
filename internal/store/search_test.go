package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/textsearch"
)

func roleEntry(key, role, content string) api.TranscriptEntry {
	return api.TranscriptEntry{Key: key, At: time.Now().UTC().Truncate(time.Millisecond), Role: role, Content: content}
}

func search(t *testing.T, s *Store, q string) []SearchCandidate {
	t.Helper()
	c, err := s.SearchCandidates(context.Background(), SearchQuery{TSQuery: tsq(q), Fragments: textsearch.Parse(q).Fragments()}, 50)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func chunkCount(t *testing.T, s *Store, sessionID string) int {
	t.Helper()
	var n int
	if err := s.pool.QueryRow(context.Background(), `SELECT count(*) FROM turn_chunks WHERE session_id = $1`,
		sessionID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestSearchChunks checks that turns are found by parts of identifiers,
// with a chunk id that names where the match is, and a highlighted snippet.
func TestSearchChunks(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	w := mustWorkstation(t, s, "alice", "a")
	sess, err := s.RegisterSession(ctx, w, NewSession{Harness: api.HarnessClaudeCode, HarnessSessionID: "h", Repo: "acme/api",
		Attributes: []api.Attribute{{Name: "ticket", Label: "Ticket", Value: "PROJ-1234", Visibility: api.VisibleToReaders},
			{Name: "host", Label: "Host", Value: "ownersbox", Visibility: api.VisibleToOwner}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.UpsertTurn(ctx, TurnUpload{SessionID: sess.ID, TurnSeq: 3, Entries: []api.TranscriptEntry{
		roleEntry("a", "user", "speed up the index"),
		roleEntry("b", "assistant", `Tool call Read: {"file_path":"internal/store/searchIndex.go"}`),
		roleEntry("c", "tool", "Tool result: "+strings.Repeat("filler line\n", 800)+"func rebuild() // needle"),
	}}, nil); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"searchIndex", "1234", "PROJ-1234", "searchIndex.go", "needle"} {
		if c := search(t, s, q); len(c) == 0 || c[0].Type != "turn" || c[0].TurnSeq != 3 || c[0].Chunk == "" {
			t.Errorf("%q: %+v", q, c)
		}
	}
	// a value only the owner sees is not indexed for every reader
	if c := search(t, s, "ownersbox"); len(c) != 0 {
		t.Fatalf("owner-only attribute indexed: %+v", c)
	}
	// attribute filters apply to chunks
	for filter, want := range map[string]int{"PROJ-1234": 1, "PROJ-9": 0} {
		c, err := s.SearchCandidates(ctx, SearchQuery{TSQuery: tsq("needle"), Own: []string{"alice"},
			Attributes: []api.AttributeFilter{{Name: "ticket", Value: filter}}}, 10)
		if err != nil || len(c) != want {
			t.Fatalf("filter %s: %+v %v", filter, c, err)
		}
	}
	c := search(t, s, "needle")
	ref, err := api.ParseChunkID(c[0].Chunk)
	if err != nil || ref.SessionID != sess.ID || ref.TurnSeq != 3 || ref.Part != 2 || ref.Byte == 0 {
		t.Fatalf("chunk %q %+v %v", c[0].Chunk, ref, err)
	}
	hits := []api.SearchHit{c[0].SearchHit}
	if err := s.Snippets(ctx, textsearch.Parse("needle"), hits); err != nil || !strings.Contains(hits[0].Snippet, "**needle**") {
		t.Fatalf("snippet %q %v", hits[0].Snippet, err)
	}
}

// TestSearchWeights checks that a word in a prompt outranks the same word
// in long tool output.
func TestSearchWeights(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	w := mustWorkstation(t, s, "alice", "a")
	sess := mustSession(t, s, w, "h", "acme/api")
	upload := func(seq int64, entries ...api.TranscriptEntry) {
		if _, _, err := s.UpsertTurn(ctx, TurnUpload{SessionID: sess.ID, TurnSeq: seq, Entries: entries}, nil); err != nil {
			t.Fatal(err)
		}
	}
	upload(1, roleEntry("a", "user", "run it"), roleEntry("b", "tool",
		"Tool result: "+strings.Repeat("rebalance rebalance worker started\n", 60)))
	upload(2, roleEntry("a", "user", "why does the consumer rebalance so often"))
	if c := search(t, s, "rebalance"); len(c) != 2 || c[0].TurnSeq != 2 {
		t.Fatalf("ranking %+v", c)
	}
}

// TestChunksFollowTurns checks that rewriting and deleting turns rewrites
// and deletes their chunks: appends, redactions, deletions and retention.
func TestChunksFollowTurns(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	w := mustWorkstation(t, s, "alice", "a")
	sess := mustSession(t, s, w, "h", "acme/api")
	if _, _, err := s.UpsertTurn(ctx, TurnUpload{SessionID: sess.ID, TurnSeq: 1,
		Entries: []api.TranscriptEntry{entry("a", "the secret plan")}}, nil); err != nil {
		t.Fatal(err)
	}
	turn, _, err := s.UpsertTurn(ctx, TurnUpload{SessionID: sess.ID, TurnSeq: 1,
		Entries: []api.TranscriptEntry{entry("b", "appended words")}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(search(t, s, "appended")) != 1 || len(search(t, s, "secret plan")) != 1 {
		t.Fatal("append not indexed")
	}
	if _, err := s.RedactTurn(ctx, turn, []api.TranscriptEntry{entry("a", "the [retracted:x]"), entry("b", "appended words")},
		"x", nil); err != nil {
		t.Fatal(err)
	}
	if c := search(t, s, "secret"); len(c) != 0 {
		t.Fatalf("redacted text still found: %+v", c)
	}
	if _, err := s.DeleteTurns(ctx, TurnFilter{SessionID: sess.ID, TurnSeq: 1}, "alice"); err != nil {
		t.Fatal(err)
	}
	if n := chunkCount(t, s, sess.ID); n != 0 {
		t.Fatalf("%d chunks left after deletion", n)
	}

	if _, _, err := s.UpsertTurn(ctx, TurnUpload{SessionID: sess.ID, TurnSeq: 2,
		Entries: []api.TranscriptEntry{entry("a", "expiring")}}, nil); err != nil {
		t.Fatal(err)
	}
	if n, err := s.DeleteExpiredTurns(ctx, time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("expired %d %v", n, err)
	}
	if n := chunkCount(t, s, sess.ID); n != 0 {
		t.Fatalf("%d chunks left after retention", n)
	}

	// a private session stores nothing, chunks included
	private := true
	if _, err := s.UpdateSession(ctx, sess.ID, SessionUpdate{Private: &private}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.UpsertTurn(ctx, TurnUpload{SessionID: sess.ID, TurnSeq: 3,
		Entries: []api.TranscriptEntry{entry("a", "private words")}}, nil); err == nil {
		t.Fatal("upload to a private session")
	}
	if n := chunkCount(t, s, sess.ID); n != 0 || len(search(t, s, "private")) != 0 {
		t.Fatalf("private session indexed: %d chunks", n)
	}
}

// TestIndexBacklog checks that turns, messages and summaries from before
// chunked search stay searchable and are indexed by IndexBacklog, once.
func TestIndexBacklog(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	w := mustWorkstation(t, s, "alice", "a")
	sess := mustSession(t, s, w, "h", "acme/api")
	if _, _, err := s.UpsertTurn(ctx, TurnUpload{SessionID: sess.ID, TurnSeq: 1,
		Entries: []api.TranscriptEntry{entry("a", "see uploadRetry.go")}}, nil); err != nil {
		t.Fatal(err)
	}
	room, _ := s.EnsureRoom(ctx, api.RoomRepo, "acme/api", "")
	none := func(Room, []Session, Message) []api.Delivery { return nil }
	if _, _, err := s.PostMessage(ctx, NewMessage{RoomID: room.ID, Author: api.Principal{Person: "alice", SessionID: sess.ID},
		Kind: api.KindNote, Body: "PROJ-77 is done", ExpiresAt: time.Now().Add(time.Hour)}, none); err != nil {
		t.Fatal(err)
	}
	// make them look like rows of the previous version
	for _, sql := range []string{
		`DELETE FROM turn_chunks`,
		`UPDATE turns SET chunked = false, index_text = 'user: see uploadRetry.go'`,
		`UPDATE messages SET terms_tsv = NULL`,
		`INSERT INTO summaries (session_id, person, state, text) VALUES ('` + sess.ID + `', 'alice', 'done', 'fixed fxRateCache')`,
	} {
		if _, err := s.pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if c := search(t, s, "uploadRetry.go"); len(c) != 1 || c[0].Chunk != "" {
		t.Fatalf("turn that is not chunked: %+v", c)
	}
	if len(search(t, s, "77")) != 0 || len(search(t, s, "fxRateCache")) != 1 {
		t.Fatal("expansion before the backlog ran")
	}
	n, err := s.IndexBacklog(ctx, nil, 100)
	if err != nil || n != 3 {
		t.Fatalf("indexed %d %v", n, err)
	}
	if n, err := s.IndexBacklog(ctx, nil, 100); err != nil || n != 0 {
		t.Fatalf("second run indexed %d %v", n, err)
	}
	if c := search(t, s, "uploadRetry"); len(c) != 1 || c[0].Chunk == "" {
		t.Fatalf("chunked turn: %+v", c)
	}
	if c := search(t, s, "77"); len(c) != 1 || c[0].Type != "message" {
		t.Fatalf("message terms: %+v", c)
	}
	if c := search(t, s, "rate cache"); len(c) != 1 || c[0].Type != "summary" {
		t.Fatalf("summary terms: %+v", c)
	}
}

// TestSearchTrigram checks that the trigram index finds a fragment that
// is no word of its own, and that search works without it.
func TestSearchTrigram(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	w := mustWorkstation(t, s, "alice", "a")
	sess := mustSession(t, s, w, "h", "acme/api")
	if _, _, err := s.UpsertTurn(ctx, TurnUpload{SessionID: sess.ID, TurnSeq: 1,
		Entries: []api.TranscriptEntry{entry("a", "opened internal/store/searchIndexer.go")}}, nil); err != nil {
		t.Fatal(err)
	}
	if c := search(t, s, "searchIndexe"); len(c) != 0 {
		t.Fatalf("found without the trigram index: %+v", c)
	}
	ok, err := s.EnableTrigram(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Skip("pg_trgm is not available")
	}
	if c := search(t, s, "searchIndexe"); len(c) != 1 || c[0].TurnSeq != 1 {
		t.Fatalf("trigram search %+v", c)
	}
	// a fragment and a word that matches by full text fuse
	if c := search(t, s, "searchIndexe opened"); len(c) != 1 {
		t.Fatalf("fused search %+v", c)
	}
}
