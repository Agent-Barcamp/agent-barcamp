package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

func (a actor) session() api.Session {
	a.t.Helper()
	var out api.Session
	a.must(http.StatusOK, "GET", "/api/v1/sessions/"+a.id, nil, &out)
	return out
}

// beat is a helper's heartbeat: the state alone, without registering again.
func (a actor) beat(state api.SessionState) api.Session {
	a.t.Helper()
	var out api.Session
	a.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+a.id, api.UpdateSessionRequest{State: &state}, &out)
	return out
}

func (a actor) end() {
	a.t.Helper()
	a.must(http.StatusOK, "POST", "/api/v1/sessions/"+a.id+"/end", nil, nil)
}

func maintain(t *testing.T, r *replica) {
	t.Helper()
	ran, err := r.srv.Store.WithJobLock(context.Background(), r.srv.maintain)
	if err != nil {
		t.Fatal(err)
	}
	if !ran {
		t.Fatal("maintenance was skipped: something else holds its lock")
	}
}

// presences are the states of the presence events of a session, oldest
// first.
func presences(t *testing.T, r *replica, sessionID string) []string {
	t.Helper()
	var out []string
	if err := r.pool.QueryRow(context.Background(), `SELECT COALESCE(array_agg(payload->'presence'->'session'->>'state' ORDER BY seq), '{}')
		FROM events WHERE session_id = $1 AND type = 'presence.changed'`, sessionID).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSilentSessionsAreStopped(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	carol := startActor(t, r, "dev:carol:acme-devs", "acme/api")
	file, long := pathScope("acme/api", "Makefile"), pathScope("acme/api", "long")
	alice.declare(api.Claims, file)
	// whose workstation hears of the stop
	alice.bare("beside", "acme/web")
	alice.must(http.StatusOK, "POST", "/api/v1/sessions/"+alice.id+"/responsibilities", api.DeclareRequest{
		Kind: api.Claims, Scopes: []api.Scope{long}, Term: api.Term{DurationSeconds: 3600}}, nil)
	before := len(presences(t, r, alice.id))
	silence(t, r, alice.id, "25 hours")
	silence(t, r, carol.id, "23 hours")

	maintain(t, r)
	got := alice.session()
	if got.State != api.StateEnded || got.EndedAt == nil || got.AwaySince != nil {
		t.Fatalf("silent for longer than the term: %+v", got)
	}
	// stopped since it was last heard from
	if ago := time.Since(*got.EndedAt); ago < 25*time.Hour || ago > 26*time.Hour {
		t.Fatalf("stopped %v ago", ago)
	}
	if s := carol.session(); s.State != api.StateAway || s.EndedAt != nil {
		t.Fatalf("seen within the term: %+v", s)
	}
	want(t, "what lasts while it runs", holders(bob.lookup(file)))
	if held := bob.lookup(long); len(held) != 1 || !held[0].Stopped {
		t.Fatalf("what outlives it: %+v", held)
	}
	var count api.SessionCount
	bob.must(http.StatusOK, "GET", "/api/v1/sessions/count?state=ended", nil, &count)
	if count.Count != 1 {
		t.Fatalf("stopped sessions: %d", count.Count)
	}
	maintain(t, r)
	want(t, "presence", presences(t, r, alice.id)[before:], "ended")
}

// A laptop that slept past the term: its helper heartbeats again without
// registering.
func TestSilentlyStoppedSessionComesBack(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	file := pathScope("acme/api", "Makefile")
	alice.declare(api.Claims, file)
	// whose workstation hears of the stop
	alice.bare("beside", "acme/web")
	before := len(presences(t, r, alice.id))
	silence(t, r, alice.id, "64 hours")
	maintain(t, r)
	maintain(t, r)

	if s := alice.beat(api.StateBusy); s.State != api.StateBusy || s.EndedAt != nil {
		t.Fatalf("after the heartbeat: %+v", s)
	}
	want(t, "presence", presences(t, r, alice.id)[before:], "ended", "busy")
	want(t, "the claim is back", holders(bob.lookup(file)), alice.id)
	alice.say(api.KindNote, "awake", pathScope("acme/api", "x"))
	var online []api.Presence
	bob.must(http.StatusOK, "GET", "/api/v1/presence?repo="+bob.repo, nil, &online)
	if !slices.ContainsFunc(online, func(p api.Presence) bool { return p.Session.ID == alice.id }) {
		t.Fatalf("not back online: %+v", online)
	}
}

// Only the server's own stop is undone by a heartbeat.
func TestLateHeartbeatLeavesAnEndedSessionEnded(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	for name, stop := range map[string]func(actor){
		"ended by its helper": actor.end,
		"ended by its helper after the server stopped it": func(a actor) {
			silence(t, r, a.id, "25 hours")
			maintain(t, r)
			a.end()
		},
		"of a revoked workstation after the server stopped it": nil,
	} {
		t.Run(name, func(t *testing.T) {
			alice := startActor(t, r, "dev:alice:acme-devs", "acme/"+strings.ReplaceAll(name, " ", "-"))
			scope := pathScope(alice.repo, "Makefile")
			alice.declare(api.Claims, scope)
			if stop == nil {
				silence(t, r, alice.id, "25 hours")
				maintain(t, r)
				var ws string
				if err := r.pool.QueryRow(context.Background(), `SELECT workstation_id FROM sessions WHERE id = $1`, alice.id).Scan(&ws); err != nil {
					t.Fatal(err)
				}
				r.client(t, "dev:alice").must(http.StatusNoContent, "DELETE", "/api/v1/workstations/"+ws, nil, nil)
			} else {
				stop(alice)
				if s := alice.beat(api.StateIdle); s.State != api.StateEnded || s.EndedAt == nil {
					t.Fatalf("after a late heartbeat: %+v", s)
				}
			}
			maintain(t, r)
			want(t, "its claim is gone", holders(bob.lookup(scope)))
			var left int
			if err := r.pool.QueryRow(context.Background(),
				`SELECT count(*) FROM responsibilities WHERE session_id = $1`, alice.id).Scan(&left); err != nil {
				t.Fatal(err)
			}
			if left != 0 {
				t.Fatalf("%d responsibilities kept", left)
			}
		})
	}
}

// An end or a stop that commits while a heartbeat is on its way.
func TestHeartbeatRacingAStop(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	for name, tc := range map[string]struct {
		stop     string
		state    api.SessionState
		presence []string
	}{
		"end by the helper":  {`state = 'ended', ended_at = now()`, api.StateEnded, nil},
		"stop by the server": {`state = 'ended', ended_at = last_seen_at, silent_end = last_seen_at`, api.StateBusy, []string{"busy"}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			alice := startActor(t, r, "dev:alice:acme-devs", "acme/"+string(tc.state))
			before := len(presences(t, r, alice.id))
			tx, err := r.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, `UPDATE sessions SET `+tc.stop+` WHERE id = $1`, alice.id); err != nil {
				t.Fatal(err)
			}
			var (
				wg  sync.WaitGroup
				got api.Session
			)
			wg.Go(func() {
				alice.client.do("PATCH", "/api/v1/sessions/"+alice.id, api.UpdateSessionRequest{State: ptr(api.StateBusy)}, &got)
			})
			time.Sleep(200 * time.Millisecond)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			wg.Wait()
			if got.State != tc.state || (got.EndedAt == nil) != (tc.state == api.StateBusy) {
				t.Fatalf("got %+v", got)
			}
			want(t, "presence", presences(t, r, alice.id)[before:], tc.presence...)
		})
	}
}

func TestResumeRevivesASilentlyStoppedSession(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	file := pathScope("acme/api", "Makefile")
	alice.declare(api.Claims, file)
	alice.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+alice.id, map[string]any{"private": true}, nil)
	silence(t, r, alice.id, "25 hours")
	maintain(t, r)
	if s := alice.session(); s.State != api.StateEnded || !s.Private {
		t.Fatalf("private session: %+v", s)
	}
	res := alice.register("aliceacme/api", "acme/api", "")
	if res.Session.ID != alice.id || res.Session.State != api.StateIdle || res.Session.EndedAt != nil || !res.Session.Private {
		t.Fatalf("resumed: %+v", res.Session)
	}
	want(t, "the declared claim is back", holders(bob.lookup(file)), alice.id)
}

// Every replica runs maintenance; the first run after an update meets a
// backlog. Only those who share a room with a session hear of its end.
func TestSilentBacklog(t *testing.T) {
	replicas := newCluster(t, 2, nil)
	r := replicas[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	startActor(t, r, "dev:bob:acme-devs", "acme/api")
	sql(t, r, `INSERT INTO sessions (person, workstation_id, harness, harness_session_id, last_seen_at)
		SELECT person, workstation_id, harness, 'old' || n, now() - interval '30 days'
		FROM sessions, generate_series(1, 1234) n WHERE id = $1`, alice.id)
	before := len(presences(t, r, alice.id))
	// whose workstation hears of each stop, once
	alice.bare("beside", "acme/api")
	silence(t, r, alice.id, "25 hours")

	var wg sync.WaitGroup
	for _, rep := range replicas {
		wg.Go(func() {
			if err := rep.srv.Maintain(context.Background()); err != nil {
				t.Error(err)
			}
		})
		// and past the job lock, as two statements on the same rows
		wg.Go(func() {
			if err := rep.srv.Store.EndSilentSessions(context.Background(), 24*time.Hour); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	var open, events int
	if err := r.pool.QueryRow(context.Background(), `SELECT
		(SELECT count(*) FROM sessions WHERE ended_at IS NULL AND last_seen_at < now() - interval '24 hours'),
		(SELECT count(*) FROM events WHERE type = 'presence.changed' AND payload->'presence'->'session'->>'state' = 'ended')`).
		Scan(&open, &events); err != nil {
		t.Fatal(err)
	}
	if open != 0 || events != 1235 {
		t.Fatalf("%d still open, %d events", open, events)
	}
	want(t, "presence", presences(t, r, alice.id)[before:], "ended")
}
