package store

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/testdb"
)

func attr(name, value string) api.Attribute {
	return api.Attribute{Name: name, Value: value, Visibility: api.VisibleToReaders}
}

func attributeNames(attrs []api.Attribute) []string {
	var out []string
	for _, a := range attrs {
		out = append(out, a.Name+"="+a.Value)
	}
	return out
}

func TestSessionAttributes(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	w := mustWorkstation(t, s, "alice", "laptop")
	owner := api.Attribute{Name: "email", Value: "a@example.org", Visibility: api.VisibleToOwner}
	working := api.Attribute{Name: "working_on", Value: "login", Visibility: api.VisibleToReaders, Transcript: true}
	sess, err := s.RegisterSession(ctx, w, NewSession{Harness: api.HarnessClaudeCode, HarnessSessionID: "h1", Repo: "acme/api",
		Attributes: []api.Attribute{attr("ticket", "PROJ-1"), owner, working}})
	if err != nil {
		t.Fatal(err)
	}
	if got := attributeNames(sess.Attributes); !slices.Equal(got, []string{"ticket=PROJ-1", "email=a@example.org", "working_on=login"}) {
		t.Fatalf("registered %v", got)
	}
	bob := mustWorkstation(t, s, "bob", "desk")
	other, err := s.RegisterSession(ctx, bob, NewSession{Harness: api.HarnessCodex, HarnessSessionID: "h2", Repo: "acme/api",
		Attributes: []api.Attribute{attr("ticket", "PROJ-2"), {Name: "email", Value: "a@example.org", Visibility: api.VisibleToOwner}}})
	if err != nil {
		t.Fatal(err)
	}

	list := func(f SessionFilter) []string {
		t.Helper()
		f.Limit = 10
		got, err := s.ListSessions(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, g := range got {
			ids = append(ids, g.HarnessSessionID)
		}
		slices.Sort(ids)
		return ids
	}
	if got := list(SessionFilter{Attributes: []api.AttributeFilter{{Name: "ticket", Value: "PROJ-1"}}}); !slices.Equal(got, []string{"h1"}) {
		t.Errorf("ticket filter %v", got)
	}
	if got := list(SessionFilter{Attributes: []api.AttributeFilter{{Name: "ticket", Value: "PROJ-1"}, {Name: "working_on", Value: "login"}}}); !slices.Equal(got, []string{"h1"}) {
		t.Errorf("two filters %v", got)
	}
	if got := list(SessionFilter{Attributes: []api.AttributeFilter{{Name: "ticket", Value: "PROJ-1"}, {Name: "working_on", Value: "x"}}}); len(got) != 0 {
		t.Errorf("mismatching second filter %v", got)
	}
	// An owner-only value matches only the owner's own sessions, so a
	// filter cannot probe it.
	emailFilter := []api.AttributeFilter{{Name: "email", Value: "a@example.org"}}
	if got := list(SessionFilter{Attributes: emailFilter}); len(got) != 0 {
		t.Errorf("owner-only value matched for a stranger %v", got)
	}
	if got := list(SessionFilter{Attributes: emailFilter, Own: []string{"alice"}}); !slices.Equal(got, []string{"h1"}) {
		t.Errorf("owner-only value for its owner %v", got)
	}

	// Attributes are replaced as a whole; a private session keeps none
	// derived from its transcript, also when they are sent again later.
	repl := []api.Attribute{attr("ticket", "PROJ-3"), working}
	upd, err := s.UpdateSession(ctx, sess.ID, SessionUpdate{Attributes: &repl})
	if err != nil || !slices.Equal(attributeNames(upd.Attributes), []string{"ticket=PROJ-3", "working_on=login"}) {
		t.Fatalf("replaced %v %v", upd.Attributes, err)
	}
	private := true
	if upd, err = s.UpdateSession(ctx, sess.ID, SessionUpdate{Private: &private}); err != nil || !slices.Equal(attributeNames(upd.Attributes), []string{"ticket=PROJ-3"}) {
		t.Fatalf("made private %v %v", upd.Attributes, err)
	}
	if upd, err = s.UpdateSession(ctx, sess.ID, SessionUpdate{Attributes: &repl}); err != nil || !slices.Equal(attributeNames(upd.Attributes), []string{"ticket=PROJ-3"}) {
		t.Fatalf("private session took a transcript attribute %v %v", upd.Attributes, err)
	}
	again, err := s.RegisterSession(ctx, w, NewSession{Harness: api.HarnessClaudeCode, HarnessSessionID: "h1", Attributes: repl})
	if err != nil || !slices.Equal(attributeNames(again.Attributes), []string{"ticket=PROJ-3"}) {
		t.Fatalf("revived private session %v %v", again.Attributes, err)
	}

	// Presence events carry no owner-only values: they reach the
	// workstations of everyone sharing a room.
	busy := api.StateBusy
	if _, err := s.UpdateSession(ctx, other.ID, SessionUpdate{State: &busy}); err != nil {
		t.Fatal(err)
	}
	var payload []byte
	if err := s.pool.QueryRow(ctx, `SELECT payload FROM events WHERE session_id = $1 ORDER BY seq DESC LIMIT 1`, other.ID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var ev api.Event
	if err := json.Unmarshal(payload, &ev); err != nil {
		t.Fatal(err)
	}
	if got := attributeNames(ev.Presence.Session.Attributes); !slices.Equal(got, []string{"ticket=PROJ-2"}) {
		t.Fatalf("presence event attributes %v", got)
	}
}

func TestMigrationMovesSessionFieldsIntoAttributes(t *testing.T) {
	ctx := context.Background()
	pool, err := Connect(ctx, testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	s := New(pool, nil)
	if err := s.migrateThrough(ctx, 4); err != nil {
		t.Fatal(err)
	}
	var wsID string
	if err := pool.QueryRow(ctx, `INSERT INTO workstations (person, name, credential_sha256)
		VALUES ('alice', 'laptop', 'x') RETURNING id`).Scan(&wsID); err != nil {
		t.Fatal(err)
	}
	var full, bare string
	if err := pool.QueryRow(ctx, `INSERT INTO sessions (person, workstation_id, harness, harness_session_id, repo, branch, ticket)
		VALUES ('alice', $1, 'codex', 'h1', 'acme/api', 'feat/PROJ-7-x', 'PROJ-7') RETURNING id`, wsID).Scan(&full); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO sessions (person, workstation_id, harness, harness_session_id)
		VALUES ('alice', $1, 'codex', 'h2') RETURNING id`, wsID).Scan(&bare); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetSession(ctx, full)
	if err != nil {
		t.Fatal(err)
	}
	want := []api.Attribute{
		{Name: "workstation", Label: "Workstation", Value: "laptop", Visibility: api.VisibleToReaders},
		{Name: "branch", Label: "Branch", Value: "feat/PROJ-7-x", Visibility: api.VisibleToReaders},
		{Name: "ticket", Label: "Ticket", Value: "PROJ-7", Visibility: api.VisibleToReaders},
	}
	if !slices.Equal(got.Attributes, want) || got.Repo != "acme/api" {
		t.Fatalf("migrated %+v", got.Session)
	}
	if got, err := s.GetSession(ctx, bare); err != nil || !slices.Equal(attributeNames(got.Attributes), []string{"workstation=laptop"}) {
		t.Fatalf("migrated bare session %+v %v", got.Attributes, err)
	}
	if found, _ := s.ListSessions(ctx, SessionFilter{Attributes: []api.AttributeFilter{{Name: "ticket", Value: "PROJ-7"}}, Limit: 5}); len(found) != 1 {
		t.Fatalf("filter on a migrated ticket found %d", len(found))
	}
	var n int
	err = pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'sessions' AND column_name IN ('branch', 'ticket')`).Scan(&n)
	if err != nil || n != 0 {
		t.Fatalf("old columns left: %d %v", n, err)
	}
}
