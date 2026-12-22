package store

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/testdb"
)

// TestMigrationGivesOldTurnsTheirSessionRepo checks that turns, their
// search chunks and summaries stored before turns carried repositories get
// their session's repository, so that they stay readable as before.
func TestMigrationGivesOldTurnsTheirSessionRepo(t *testing.T) {
	ctx := context.Background()
	pool, err := Connect(ctx, testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	s := New(pool, nil)
	if err := s.migrateThrough(ctx, 8); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsurePartitions(ctx, time.Now(), 1); err != nil {
		t.Fatal(err)
	}
	var wsID string
	if err := pool.QueryRow(ctx, `INSERT INTO workstations (person, name, credential_sha256)
		VALUES ('alice', 'laptop', 'x') RETURNING id`).Scan(&wsID); err != nil {
		t.Fatal(err)
	}
	sessions := map[string]string{}
	for hsid, repo := range map[string]string{"h1": "acme/api", "h2": ""} {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO sessions (person, workstation_id, harness, harness_session_id, repo)
			VALUES ('alice', $1, 'codex', $2, $3) RETURNING id`, wsID, hsid, repo).Scan(&id); err != nil {
			t.Fatal(err)
		}
		sessions[repo] = id
		if _, err := pool.Exec(ctx, `INSERT INTO turns (session_id, turn_seq, person, created_at, entry_keys, body, body_size, index_text, chunked)
			VALUES ($1, 1, 'alice', now(), '{a}', '[]', 2, '', true)`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO turn_chunks (session_id, turn_seq, created_at, part, part_byte, body, idents, tsv)
			SELECT session_id, turn_seq, created_at, 0, 0, 'old', '', to_tsvector('simple', 'old') FROM turns
			WHERE session_id = $1`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO summaries (session_id, person, state, text) VALUES ($1, 'alice', 'done', 'old')`, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for repo, id := range sessions {
		sess, err := s.GetSession(ctx, id)
		if err != nil || sess.SessionHandle == "" {
			t.Fatalf("missing handle after migration: %v %v", sess, err)
		}

		want := []string{}
		if repo != "" {
			want = []string{repo}
		}
		var turn, chunk, summary, session []string
		var unscoped bool
		if err := pool.QueryRow(ctx, `SELECT (SELECT repos FROM turns WHERE session_id = $1),
				(SELECT repos FROM turn_chunks WHERE session_id = $1),
				(SELECT repos FROM summaries WHERE session_id = $1),
				(SELECT unscoped FROM summaries WHERE session_id = $1),
				(SELECT repos FROM sessions WHERE id = $1)`, id).Scan(&turn, &chunk, &summary, &unscoped, &session); err != nil {
			t.Fatal(err)
		}
		for name, got := range map[string][]string{"turn": turn, "chunk": chunk, "summary": summary, "session": session} {
			if !slices.Equal(got, want) {
				t.Errorf("session in %q: %s repos %v, want %v", repo, name, got, want)
			}
		}
		if unscoped != (repo == "") {
			t.Errorf("session in %q: summary unscoped %v", repo, unscoped)
		}
	}
}
