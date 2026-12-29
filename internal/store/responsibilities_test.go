package store

import (
	"context"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// A private or ended session holds no standing rows, also where a server
// that does not know them made it so and left them.
func TestSetStandingOfAPrivateOrEndedSession(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	w := mustWorkstation(t, s, "alice", "laptop")
	sess := mustSession(t, s, w, "h1", "acme/api")
	st := Standing{Repo: "acme/api", Reported: true, Add: []NewResponsibility{{
		Scope: api.Scope{Kind: api.ScopeRepo, Repo: "acme/api"}, Kind: api.WorkingOn, ExpiresAt: time.Now().Add(time.Hour)}}}
	count := func() (n int) {
		t.Helper()
		if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM responsibilities WHERE session_id = $1`, sess.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, change := range []string{`private = true`, `private = false, state = 'ended', ended_at = now()`} {
		if _, err := s.SetStanding(ctx, sess.ID, st); err != nil || count() != 1 {
			t.Fatalf("standing: %d rows, %v", count(), err)
		}
		groups, err := s.ResponsibilityGroups(ctx)
		if err != nil || len(groups) != 1 || groups[0].Scope.Key != "" {
			t.Fatalf("groups %+v, %v", groups, err)
		}
		if _, err := s.pool.Exec(ctx, `UPDATE sessions SET `+change+` WHERE id = $1`, sess.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetStanding(ctx, sess.ID, st); err != nil || count() != 0 {
			t.Fatalf("after %s: %d rows, %v", change, count(), err)
		}
		if _, err := s.pool.Exec(ctx, `UPDATE sessions SET private = false WHERE id = $1`, sess.ID); err != nil {
			t.Fatal(err)
		}
	}
}
