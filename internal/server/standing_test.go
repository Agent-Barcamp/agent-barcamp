package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/providers"
)

func branchScope(repo, b string) api.Scope {
	return api.Scope{Kind: api.ScopeBranch, Repo: repo, Key: b}
}
func mrScope(repo, n string) api.Scope {
	return api.Scope{Kind: api.ScopeMergeRequest, Repo: repo, Key: n}
}
func ticketScope(key string) api.Scope { return api.Scope{Kind: api.ScopeTicket, Key: key} }

// settle waits until the standing responsibilities of earlier requests are
// recorded.
func settle(r *replica) { r.srv.WaitStanding() }

// show reports the scopes the session's attributes show, as a heartbeat does.
func (a actor) show(r *replica, scopes ...api.Scope) {
	a.t.Helper()
	list := append([]api.Scope{}, scopes...)
	a.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+a.id, api.UpdateSessionRequest{Scopes: &list}, nil)
	settle(r)
}

func (a actor) update(r *replica, req api.UpdateSessionRequest) {
	a.t.Helper()
	a.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+a.id, req, nil)
	settle(r)
}

// held lists a session's responsibilities as "kind scope origin".
func (a actor) held(r *replica) []string {
	a.t.Helper()
	settle(r)
	var list []api.Responsibility
	a.must(http.StatusOK, "GET", "/api/v1/sessions/"+a.id+"/responsibilities", nil, &list)
	out := []string{}
	for _, x := range list {
		out = append(out, string(x.Kind)+" "+x.Scope.Ref("")+" "+string(x.Origin))
	}
	slices.Sort(out)
	return out
}

// A session holds its repository from the start, also with a helper that
// reports no scopes, and that counts only for the repository as a whole.
func TestDerivedRepositoryCountsForTheWholeRepositoryOnly(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	dave := startActor(t, r, "dev:dave:acme-devs", "acme/api")
	erin := startActor(t, r, "dev:erin:acme-devs", "acme/api")
	settle(r)
	want(t, "held from the start", bob.held(r), "working_on repo:acme/api derived")

	// a question about one file wakes nobody, a warning reaches nobody
	for _, sc := range []api.Scope{pathScope("acme/api", "ci/a.yml"), branchScope("acme/api", "x"), mrScope("acme/api", "4")} {
		want(t, "who "+sc.Ref("acme/api"), holders(alice.lookup(sc)))
		for _, kind := range []api.MessageKind{api.KindQuestion, api.KindWarning} {
			res := alice.say(kind, "about "+sc.Ref("acme/api"), sc)
			if !res.Reach.NobodyResponsible || len(res.Reach.Sessions) != 0 {
				t.Fatalf("%s about %s reached %+v", kind, sc.Ref("acme/api"), res.Reach)
			}
		}
	}
	// only the one that holds the path is asked
	dave.touch(true, pathScope("acme/api", "ci/a.yml"))
	res := alice.say(api.KindQuestion, "and now?", pathScope("acme/api", "ci/a.yml"))
	want(t, "asked about the path", reached(res.Reach), dave.id+" wake")
	if c := alice.declare(api.Claims, pathScope("acme/api", "ci")); len(c.Overlaps) != 1 {
		t.Fatalf("overlaps of a path claim: %+v", c.Overlaps)
	}

	// about the whole repository: a warning reaches all, a question only
	// who claims all of it
	res = alice.say(api.KindWarning, "force push", repoScope("acme/api"))
	all := []string{bob.id + " boundary", dave.id + " boundary", erin.id + " boundary"}
	slices.Sort(all)
	want(t, "warned", reached(res.Reach), all...)
	res = alice.say(api.KindQuestion, "who?", repoScope("acme/api"))
	if !res.Reach.NobodyResponsible {
		t.Fatalf("a question woke %+v", res.Reach)
	}
	erin.declare(api.Claims, repoScope("acme/api"))
	res = alice.say(api.KindQuestion, "who now?", repoScope("acme/api"))
	want(t, "asked", reached(res.Reach), erin.id+" wake")
	for _, x := range bob.lookup(repoScope("acme/api")) {
		if x.Scope.Kind == api.ScopeRepo && x.Scope.Key != "" {
			t.Fatalf("a repo scope with a key: %+v", x.Scope)
		}
	}
}

func TestDerivedRepositoriesDoNotCrowdOutOthers(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	settle(r)
	sql(t, r, `WITH s AS (INSERT INTO sessions (person, display_name, workstation_id, harness, harness_session_id, repo, attributes)
			SELECT person, display_name, workstation_id, harness, 'many' || i, repo, attributes
			FROM sessions, generate_series(1, 600) i WHERE id = $1 RETURNING id)
		INSERT INTO responsibilities (session_id, scope_kind, scope_repo, scope_key, kind, origin, while_session, expires_at)
		SELECT s.id, r.scope_kind, r.scope_repo, r.scope_key, r.kind, r.origin, r.while_session, r.expires_at
		FROM s, responsibilities r WHERE r.session_id = $1`, bob.id)
	bob.touch(true, pathScope("acme/api", "a.go"))
	sql(t, r, `UPDATE responsibilities SET updated_at = now() - interval '1 minute' WHERE scope_kind = 'path'`)
	want(t, "the holder of the path", holders(alice.lookup(pathScope("acme/api", "a.go"))), bob.id)
	got := alice.lookup(repoScope("acme/api"))
	if !slices.ContainsFunc(got, func(x api.Responsibility) bool { return x.Scope.Kind == api.ScopePath }) {
		t.Fatalf("the path is crowded out of the repository's lookup: %d rows", len(got))
	}
}

func TestStandingResponsibilitiesFollowTheSession(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	alice.show(r, branchScope("acme/api", "ACME-1"), ticketScope("ACME-1"), mrScope("acme/api", "7"))
	want(t, "from the start", alice.held(r), "working_on branch:acme/api:ACME-1 derived",
		"working_on merge_request:acme/api:7 derived", "working_on repo:acme/api derived", "working_on ticket:ACME-1 derived")

	// standing rows count as now while the session is online
	sql(t, r, `UPDATE responsibilities SET updated_at = now() - interval '2 hours'`)
	got := bob.lookup(ticketScope("ACME-1"))
	if len(got) != 1 || got[0].Activity != api.ActiveNow {
		t.Fatalf("an old standing row: %+v", got)
	}
	// a touched path keeps today's rule
	alice.touch(true, pathScope("acme/api", "a.go"), branchScope("acme/api", "ACME-1"))
	sql(t, r, `UPDATE responsibilities SET updated_at = now() - interval '20 minutes' WHERE scope_kind = 'path'`)
	if got := bob.lookup(pathScope("acme/api", "a.go")); len(got) != 1 || got[0].Activity != api.ActiveRecent {
		t.Fatalf("a touched path: %+v", got)
	}

	// declared rows stay as they are, also on the same scope
	alice.declare(api.Claims, branchScope("acme/api", "ACME-1"))
	alice.declare(api.WorkingOn, ticketScope("ACME-1"))
	// a branch switch; the merge request is gone, and so is the ticket
	alice.show(r, branchScope("acme/api", "other"))
	want(t, "after a switch", alice.held(r), "claims branch:acme/api:ACME-1 declared", "working_on branch:acme/api:other derived",
		"working_on path:acme/api:a.go derived", "working_on repo:acme/api derived", "working_on ticket:ACME-1 declared")
	// a heartbeat without scopes, such as going private and back, keeps them
	busy := api.StateBusy
	alice.update(r, api.UpdateSessionRequest{State: &busy})
	if got := alice.held(r); !slices.Contains(got, "working_on branch:acme/api:other derived") {
		t.Fatalf("after a plain heartbeat %v", got)
	}

	alice.must(http.StatusOK, "POST", "/api/v1/sessions/"+alice.id+"/end", nil, nil)
	settle(r)
	want(t, "ended", alice.held(r))
}

func TestPrivateAndChatOffHoldNothingStanding(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	alice.show(r, branchScope("acme/api", "x"))
	yes, no := true, false
	alice.update(r, api.UpdateSessionRequest{Private: &yes})
	want(t, "private", alice.held(r))
	alice.show(r, branchScope("acme/api", "x"))
	want(t, "private, a heartbeat", alice.held(r))
	alice.update(r, api.UpdateSessionRequest{Private: &no})
	want(t, "public again", alice.held(r), "working_on repo:acme/api derived")

	alice.must(http.StatusOK, "PUT", "/api/v1/me/preferences", api.Preferences{Chat: api.PreferenceOff}, nil)
	alice.show(r, branchScope("acme/api", "x"))
	var rows int
	if err := r.pool.QueryRow(context.Background(), `SELECT count(*) FROM responsibilities`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("with chat off: %d rows, %v", rows, err)
	}
}

func TestStandingScopesKeepToKindsAndPermissions(t *testing.T) {
	r := newCluster(t, 1, func(c *Config) { c.ScopeKinds = "branch,ticket,path" })[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	alice.show(r, branchScope("acme/api", "x"), mrScope("acme/api", "7"), branchScope("secret/x", "main"))
	want(t, "held", alice.held(r), "working_on branch:acme/api:x derived")
	// an unreadable repository of the session gives nothing
	bob := startActor(t, r, "dev:bob:acme-devs", "secret/x")
	bob.show(r, branchScope("secret/x", "main"), ticketScope("ACME-2"))
	want(t, "an unreadable repository", bob.held(r))
}

// A slow or failing provider neither delays nor fails a registration.
func TestStandingWaitsForNoProvider(t *testing.T) {
	release := make(chan struct{})
	var tasks slowTasks
	r := newClusterWith(t, 1, nil, func(d *Deps) {
		tasks = slowTasks{TaskProvider: d.Tasks, release: release}
		d.Tasks = tasks
	})[0]
	c := r.client(t, "dev:alice:acme-devs").enrol("alice")
	done := make(chan api.RegisterSessionResponse, 1)
	go func() {
		var res api.RegisterSessionResponse
		list := []api.Scope{ticketScope("ACME-1"), branchScope("acme/api", "x")}
		c.must(http.StatusOK, "POST", "/api/v1/sessions", api.RegisterSessionRequest{Harness: api.HarnessClaudeCode,
			HarnessSessionID: "slow", Repo: "acme/api", Scopes: &list}, &res)
		done <- res
	}()
	var res api.RegisterSessionResponse
	select {
	case res = <-done:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("registration waits for the provider")
	}
	close(release)
	alice := actor{client: c, id: res.Session.ID}
	// a provider that failed refuses nothing, as when declaring
	want(t, "held", alice.held(r), "working_on branch:acme/api:x derived", "working_on repo:acme/api derived",
		"working_on ticket:ACME-1 derived")
}

type slowTasks struct {
	providers.TaskProvider
	release chan struct{}
}

func (s slowTasks) Lookup(ctx context.Context, _ string) (providers.Task, error) {
	select {
	case <-s.release:
	case <-ctx.Done():
	}
	return providers.Task{}, errors.New("down")
}

// Recording at the start hands out no pinned note: it stays for the session
// that touches the path.
func TestStandingLeavesPinsForTheTouch(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	alice.say(api.KindNote, "generated file, do not edit", pathScope("acme/api", "gen/a.go"))
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	bob.show(r, branchScope("acme/api", "x"))
	if got := bob.touch(true, pathScope("acme/api", "gen/a.go")).Notices; len(got) != 1 {
		t.Fatalf("notices %+v", got)
	}
}

// Standing rows are stored as the provider writes a repository, else no
// resolved scope would match them.
func TestStandingRowsAreSpelledAsTheProviderDoes(t *testing.T) {
	r, _ := resolvingCluster(t)
	alice := startActor(t, r, "dev:alice:acme-devs", "Acme/API")
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	alice.show(r, branchScope("Acme/API", "feat/mine"))
	want(t, "held", alice.held(r), "working_on branch:acme/api:feat/mine derived", "working_on repo:acme/api derived")
	// an unpushed branch a peer stands on is one somebody heard of
	status, got := bob.whoIs(branchScope("acme/api", "feat/mine"), "checks")
	if status != http.StatusOK || !slices.Equal(holders(got.Responsibilities), []string{alice.id}) {
		t.Fatalf("who: %d %+v %+v", status, got, bob.lastErr)
	}
	// and a misspelled one gets it named
	if status, _ := bob.whoIs(branchScope("acme/api", "feat/mnie"), "checks"); status != http.StatusNotFound ||
		!strings.Contains(bob.lastErr.Message, "branch:acme/api:feat/mine") {
		t.Fatalf("misspelled: %d %q", status, bob.lastErr.Message)
	}
}

// A branch recorded by a touch ends like a path: the one checked out stays
// by its standing row, and one the session left does not pile up.
func TestTouchedBranchEndsLikeAPath(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	current, left := branchScope("acme/api", "current"), branchScope("acme/api", "left")
	alice.show(r, current)
	alice.touch(true, current, left)
	var list []api.Responsibility
	alice.must(http.StatusOK, "GET", "/api/v1/sessions/"+alice.id+"/responsibilities", nil, &list)
	for _, x := range list {
		hour := x.Scope.Key == "left"
		if x.Scope.Kind == api.ScopeBranch && (x.WhileSession == hour || (time.Until(x.ExpiresAt) <= time.Hour) != hour) {
			t.Fatalf("term of %s: while_session %v until %s", x.Scope.Key, x.WhileSession, x.ExpiresAt)
		}
	}
}

// Servers before stored a touched branch for as long as the session runs:
// the next heartbeat ends those not touched for an hour, and nothing else.
func TestHeartbeatEndsBranchesTouchedLongAgo(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	alice.show(r, branchScope("acme/api", "current"))
	alice.touch(true, branchScope("acme/api", "old"), branchScope("acme/api", "fresh"), mrScope("acme/api", "7"),
		ticketScope("ACME-1"))
	alice.declare(api.Claims, branchScope("acme/api", "claimed"))
	sql(t, r, `UPDATE responsibilities SET while_session = true, expires_at = now() + interval '30 days',
		updated_at = now() - interval '2 hours' WHERE session_id = $1`, alice.id)
	sql(t, r, `UPDATE responsibilities SET updated_at = now() WHERE scope_key = 'fresh'`)
	// a heartbeat without scopes, as of an older helper
	busy := api.StateBusy
	alice.update(r, api.UpdateSessionRequest{State: &busy})
	want(t, "held", alice.held(r), "claims branch:acme/api:claimed declared",
		"working_on branch:acme/api:current derived", "working_on branch:acme/api:fresh derived",
		"working_on merge_request:acme/api:7 derived", "working_on repo:acme/api derived", "working_on ticket:ACME-1 derived")
}

// Switching to a branch whose touched row ran out is coming to hold it anew.
func TestSwitchingBackToABranchThatRanOut(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	branch := branchScope("acme/api", "x")
	bob.touch(true, branch)
	sql(t, r, `UPDATE responsibilities SET expires_at = now() WHERE session_id = $1 AND scope_kind = 'branch'`, bob.id)
	q := alice.say(api.KindQuestion, "who is on x?", branch)
	waiting(t, q)
	bob.show(r, branch)
	want(t, "asked", bob.asked(r), q.ID)
}
