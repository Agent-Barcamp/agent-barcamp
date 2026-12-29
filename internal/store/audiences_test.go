package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/testdb"
)

// TestMigrationGivesOldThreadsTheirRoomsScope checks that messages that
// started a thread in a repository or task room get its scope, and that no
// other message does and none is pinned, waiting or delivered by it.
func TestMigrationGivesOldThreadsTheirRoomsScope(t *testing.T) {
	ctx := context.Background()
	pool, err := Connect(ctx, testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	s := New(pool, nil)
	if err := s.migrateThrough(ctx, 16); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsurePartitions(ctx, time.Now(), 1); err != nil {
		t.Fatal(err)
	}
	rooms := map[string]string{}
	for kind, key := range map[string]string{"repo": "acme/api", "task": "PROJ-1", "direct": "a|b", "general": "general"} {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO rooms (kind, key) VALUES ($1, $2) RETURNING id`, kind, key).Scan(&id); err != nil {
			t.Fatal(err)
		}
		rooms[kind] = id
	}
	add := func(room, kind, thread, scope string) string {
		t.Helper()
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO messages (id, room_id, author_person, kind, body, thread_id, created_at,
			expires_at, scope_kind, scope_repo, scope_key)
			VALUES (gen_random_uuid(), $1, 'alice', $2, 'old', $3, now(), now() + interval '1 day', $4,
				CASE WHEN $4::text IS NULL THEN NULL ELSE 'acme/api' END, CASE WHEN $4::text IS NULL THEN NULL ELSE 'cmd' END)
			RETURNING id`, rooms[room], kind, nullable(thread), nullable(scope)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	want := map[string]string{}
	root := add("repo", "question", "", "")
	want[root] = "repo acme/api "
	want[add("repo", "warning", "", "")] = "repo acme/api "
	want[add("task", "note", "", "")] = "ticket  PROJ-1"
	want[add("repo", "answer", "", "")] = ""
	want[add("repo", "note", root, "")] = ""
	want[add("repo", "note", "", "path")] = "path acme/api cmd"
	want[add("direct", "note", "", "")] = ""
	want[add("general", "note", "", "")] = ""

	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for id, expect := range want {
		var got string
		var untouched bool
		if err := pool.QueryRow(ctx, `SELECT COALESCE(scope_kind || ' ' || scope_repo || ' ' || scope_key, ''),
			NOT pinned AND NOT pin_tracked AND NOT scope_waits AND reached_at IS NULL AND scoped_to = '{}'
			FROM messages WHERE id = $1`, id).Scan(&got, &untouched); err != nil {
			t.Fatal(err)
		}
		if got != expect || !untouched {
			t.Errorf("message scope %q, untouched %t, want %q", got, untouched, expect)
		}
	}
	// the migrated messages show as their scope's
	history, err := s.ScopeMessages(ctx, api.Scope{Kind: api.ScopeTicket, Key: "PROJ-1"}, 0, nil, nil, 10)
	if err != nil || len(history) != 1 {
		t.Fatal(fmt.Sprint("ticket history ", len(history), err))
	}
}

// TestMigrationKeepsDirectMembershipsOnly checks that a session stays in its
// direct conversations and leaves every other room.
func TestMigrationKeepsDirectMembershipsOnly(t *testing.T) {
	ctx := context.Background()
	pool, err := Connect(ctx, testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	s := New(pool, nil)
	if err := s.migrateThrough(ctx, 17); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `WITH w AS (
			INSERT INTO workstations (person, name, credential_sha256) VALUES ('alice', 'laptop', 'x') RETURNING id),
		s AS (INSERT INTO sessions (person, workstation_id, harness, harness_session_id)
			SELECT 'alice', id, 'codex', 'h1' FROM w RETURNING id),
		r AS (INSERT INTO rooms (kind, key)
			VALUES ('repo', 'acme/api'), ('task', 'PROJ-1'), ('general', 'general'), ('direct', 'a|b') RETURNING id)
		INSERT INTO memberships (room_id, session_id) SELECT r.id, s.id FROM r, s`); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var kinds []string
	if err := pool.QueryRow(ctx, `SELECT array_agg(r.kind) FROM memberships m JOIN rooms r ON r.id = m.room_id`).
		Scan(&kinds); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(kinds, []string{"direct"}) {
		t.Fatalf("memberships left: %v", kinds)
	}
}
