package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/providers"
)

func pathScope(repo, key string) api.Scope {
	return api.Scope{Kind: api.ScopePath, Repo: repo, Key: key}
}

// actor is one session of a person on their own workstation.
type actor struct {
	*client
	id   string
	room api.Room
}

// join registers a session in repo for a person of the groups.
func join(t *testing.T, r *replica, token, repo string) actor {
	t.Helper()
	person := strings.Split(strings.TrimPrefix(token, "dev:"), ":")[0]
	c := r.client(t, token).enrol(person + "-" + strings.ReplaceAll(repo, "/", "-"))
	res := c.register(person+repo, repo, "")
	a := actor{client: c, id: res.Session.ID}
	for _, room := range res.Rooms {
		if room.Kind == api.RoomRepo {
			a.room = room
		}
	}
	settle(r)
	return a
}

func (a actor) declare(kind api.ResponsibilityKind, scopes ...api.Scope) api.DeclareResponse {
	a.t.Helper()
	var out api.DeclareResponse
	a.must(http.StatusOK, "POST", "/api/v1/sessions/"+a.id+"/responsibilities", api.DeclareRequest{Kind: kind, Scopes: scopes}, &out)
	return out
}

func (a actor) touch(record bool, scopes ...api.Scope) api.TouchResponse {
	a.t.Helper()
	var out api.TouchResponse
	a.must(http.StatusOK, "POST", "/api/v1/sessions/"+a.id+"/touch", api.TouchRequest{Scopes: scopes, Record: record}, &out)
	return out
}

func (a actor) lookup(sc api.Scope) []api.Responsibility {
	a.t.Helper()
	var out api.ScopeLookup
	q := url.Values{"kind": {string(sc.Kind)}, "repo": {sc.Repo}, "key": {sc.Key}}
	a.must(http.StatusOK, "GET", "/api/v1/responsibilities?"+q.Encode(), nil, &out)
	return out.Responsibilities
}

func (a actor) say(kind api.MessageKind, body string, sc api.Scope, mentions ...string) api.PostMessageResponse {
	a.t.Helper()
	var out api.PostMessageResponse
	a.must(http.StatusOK, "POST", "/api/v1/messages", api.PostMessageRequest{SessionID: a.id, RoomID: a.room.ID, Kind: kind,
		Body: body, Scope: &sc, Mentions: mentions}, &out)
	return out
}

// sql runs a statement on the replica's database, to age what tests cannot
// wait for.
func sql(t *testing.T, r *replica, q string, args ...any) {
	t.Helper()
	if _, err := r.pool.Exec(context.Background(), q, args...); err != nil {
		t.Fatal(err)
	}
}

func holders(list []api.Responsibility) []string {
	var out []string
	for _, x := range list {
		out = append(out, x.Holder.SessionID)
	}
	return out
}

func reached(r *api.ScopeReach) []string {
	var out []string
	for _, s := range r.Sessions {
		out = append(out, s.SessionID+" "+string(s.Urgency))
	}
	slices.Sort(out)
	return out
}

func want[T comparable](t *testing.T, what string, got []T, expected ...T) {
	t.Helper()
	if !slices.Equal(got, expected) {
		t.Fatalf("%s: got %v, want %v", what, got, expected)
	}
}

func TestResponsibilityPrefixAndRanking(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := join(t, r, "dev:alice:acme-devs", "acme/api")
	bob := join(t, r, "dev:bob:acme-devs", "acme/api")
	dave := join(t, r, "dev:dave:acme-devs", "acme/api")

	bob.touch(true, pathScope("acme/api", "ci/pipeline/a.yml"))
	claim := alice.declare(api.Claims, pathScope("acme/api", "ci/pipeline/"))
	if got := claim.Responsibilities; len(got) != 1 || got[0].Scope.Key != "ci/pipeline" || !got[0].WhileSession {
		t.Fatalf("declared %+v", got)
	}
	want(t, "overlaps of the claim", holders(claim.Overlaps), bob.id)
	alice.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+alice.id,
		map[string]any{"attributes": []api.Attribute{{Name: "ticket", Value: "ACME-7"}}}, nil)
	if got := bob.lookup(pathScope("acme/api", "ci/pipeline")); got[0].Holder.Ticket != "ACME-7" {
		t.Fatalf("the holder's ticket: %+v", got[0].Holder)
	}
	// overlapping claims never block, and rank by age
	second := dave.declare(api.Claims, pathScope("acme/api", "ci"))
	want(t, "overlaps of the second claim", holders(second.Overlaps), alice.id, bob.id)

	want(t, "below a claimed directory", holders(dave.lookup(pathScope("acme/api", "ci/pipeline/x/y.yml"))), alice.id, dave.id)
	want(t, "a sibling with the same prefix", holders(dave.lookup(pathScope("acme/api", "ci/pipeline2"))), dave.id)
	want(t, "a directory, with what is below", holders(dave.lookup(pathScope("acme/api", "ci/pipeline"))), alice.id, dave.id, bob.id)
	want(t, "another repository", holders(dave.lookup(pathScope("acme/web", "ci/pipeline"))))

	c := dave.touch(false, pathScope("acme/api", "ci/pipeline/a.yml")).Claims
	want(t, "claims of others", holders(c), alice.id)
	if !c[0].New {
		t.Fatal("first telling is not new")
	}
	if again := dave.touch(false, pathScope("acme/api", "ci/pipeline/a.yml")).Claims; len(again) != 1 || again[0].New {
		t.Fatalf("second telling %+v", again)
	}

	for _, bad := range []string{"../x", "/etc", "a/./b"} {
		alice.must(http.StatusBadRequest, "POST", "/api/v1/sessions/"+alice.id+"/responsibilities",
			api.DeclareRequest{Kind: api.Claims, Scopes: []api.Scope{pathScope("acme/api", bad)}}, nil)
	}
	alice.must(http.StatusBadRequest, "POST", "/api/v1/sessions/"+alice.id+"/responsibilities",
		api.DeclareRequest{Kind: api.Claims, Scopes: make([]api.Scope, api.MaxScopes+1)}, nil)
}

func TestResponsibilityAccess(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	carol := join(t, r, "dev:carol", "secret/x")
	erin := join(t, r, "dev:erin:acme-devs", "secret/x")
	bob := join(t, r, "dev:bob:acme-devs", "acme/api")

	secret := pathScope("secret/x", "k")
	alert := api.Scope{Kind: api.ScopeAlert, Key: "DiskFull"}
	ticket := api.Scope{Kind: api.ScopeTicket, Key: "SEC-1"}
	mine := carol.declare(api.Claims, secret, alert, ticket).Responsibilities
	for _, sc := range []api.Scope{secret, alert, ticket} {
		want(t, "a reader sees "+string(sc.Kind), holders(erin.lookup(sc)), carol.id)
		want(t, "another does not see "+string(sc.Kind), holders(bob.lookup(sc)))
	}
	var list []api.Responsibility
	bob.must(http.StatusNotFound, "GET", "/api/v1/sessions/"+carol.id+"/responsibilities", nil, &list)
	erin.must(http.StatusOK, "GET", "/api/v1/sessions/"+carol.id+"/responsibilities", nil, &list)
	// the three declared and the repository her session stands in
	if len(list) != 4 {
		t.Fatalf("carol's %+v", list)
	}
	// declaring says nothing of what the caller may not see
	if got := bob.declare(api.Claims, alert); len(got.Overlaps) != 0 {
		t.Fatalf("overlaps %+v", got.Overlaps)
	}
	// neither does posting: carol is in no room bob can post to
	if got := bob.say(api.KindQuestion, "who has it?", alert); !got.Reach.NobodyResponsible || len(got.Reach.Sessions) != 0 {
		t.Fatalf("reach %+v", got.Reach)
	}

	// nothing about an unreadable repository
	bob.must(http.StatusForbidden, "POST", "/api/v1/sessions/"+bob.id+"/responsibilities",
		api.DeclareRequest{Kind: api.Claims, Scopes: []api.Scope{secret}}, nil)
	bob.must(http.StatusForbidden, "POST", "/api/v1/messages",
		api.PostMessageRequest{SessionID: bob.id, RoomID: bob.room.ID, Kind: api.KindNote, Body: "x", Scope: &secret}, nil)
	if got := bob.touch(true, secret); len(got.Claims) != 0 || len(got.Refused) != 1 {
		t.Fatalf("touch %+v", got)
	}

	// only the session's person declares, touches and releases
	bob.must(http.StatusForbidden, "POST", "/api/v1/sessions/"+carol.id+"/responsibilities",
		api.DeclareRequest{Kind: api.Claims, Scopes: []api.Scope{alert}}, nil)
	bob.must(http.StatusForbidden, "POST", "/api/v1/sessions/"+carol.id+"/touch", api.TouchRequest{Scopes: []api.Scope{alert}}, nil)
	bob.must(http.StatusForbidden, "DELETE", "/api/v1/sessions/"+carol.id+"/responsibilities/"+mine[0].ID, nil, nil)
	bob.must(http.StatusNotFound, "DELETE", "/api/v1/sessions/"+bob.id+"/responsibilities/"+mine[0].ID, nil, nil)
	carol.must(http.StatusNoContent, "DELETE", "/api/v1/sessions/"+carol.id+"/responsibilities/"+mine[0].ID, nil, nil)

	// a claimant who may not read the message's room is not reached
	carol.declare(api.Claims, alert)
	erin.say(api.KindWarning, "in the secret room", alert)
	got := erin.say(api.KindQuestion, "who?", alert)
	want(t, "claimants who read the room", reached(got.Reach), carol.id+" wake")
	posted := actor{client: erin.client, id: erin.id, room: bob.room}.say(api.KindQuestion, "who, in acme?", alert)
	// carol claims it too, but does not read this room
	want(t, "claimants who do not read the room", reached(posted.Reach), bob.id+" wake")
}

func TestScopedDelivery(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := join(t, r, "dev:alice:acme-devs", "acme/api")
	bob := join(t, r, "dev:bob:acme-devs", "acme/api")
	dave := join(t, r, "dev:dave:acme-devs", "acme/web") // not in alice's room
	frank := join(t, r, "dev:frank:acme-devs", "acme/api")
	file := pathScope("acme/api", "Makefile")

	got := alice.say(api.KindQuestion, "who owns it?", file)
	if !got.Reach.NobodyResponsible || got.Scope == nil || *got.Scope != file {
		t.Fatalf("nobody: %+v", got)
	}
	bob.touch(true, file)
	got = alice.say(api.KindQuestion, "who is on it?", file)
	want(t, "no claim: who works on it", reached(got.Reach), bob.id+" wake")

	stream, _, _ := dave.stream("")
	dave.declare(api.Claims, file)
	got = alice.say(api.KindQuestion, "may I?", file, frank.id)
	want(t, "claimants only", reached(got.Reach), dave.id+" wake")
	ev := stream.next(api.EventMessageCreated)
	for ev.Event.Message.ID != got.ID {
		ev = stream.next(api.EventMessageCreated)
	}
	want(t, "events to a session outside the room", ev.Event.Deliveries,
		api.Delivery{SessionID: dave.id, Urgency: api.UrgencyWake, Reason: api.ReasonClaim})
	// an unacknowledged wake is sent again with its reason
	var ws string
	if err := r.pool.QueryRow(context.Background(), `SELECT workstation_id::text FROM sessions WHERE id = $1`, dave.id).Scan(&ws); err != nil {
		t.Fatal(err)
	}
	again, err := r.srv.Store.UnackedWakes(context.Background(), ws, ev.Event.Seq)
	if err != nil || len(again) == 0 {
		t.Fatalf("unacked %+v %v", again, err)
	}
	want(t, "resent", again[len(again)-1].Deliveries, api.Delivery{SessionID: dave.id, Urgency: api.UrgencyWake, Reason: api.ReasonClaim})
	var inbox api.Inbox
	dave.must(http.StatusOK, "GET", "/api/v1/me/inbox?session="+dave.id, nil, &inbox)
	// newest first; the question that nobody held may have reached dave too
	if inbox.Count == 0 || inbox.Items[0].ID != got.ID {
		t.Fatalf("inbox %+v", inbox)
	}
	var n int
	if err := r.pool.QueryRow(context.Background(), `SELECT count(*) FROM deliveries WHERE message_id = $1
		AND session_id = $2 AND urgency = 'wake'`, got.ID, frank.id).Scan(&n); err != nil || n != 1 {
		t.Fatalf("mention beside the scope: %d %v", n, err)
	}

	// nobody has a person to decide for a scope
	alice.must(http.StatusBadRequest, "POST", "/api/v1/messages", api.PostMessageRequest{SessionID: alice.id, RoomID: alice.room.ID,
		Kind: api.KindQuestion, Body: "may I?", Scope: &file, NeedsDecision: true}, nil)
	if !strings.Contains(alice.lastErr.Message, "needs_decision") {
		t.Fatalf("needs_decision with a scope: %+v", alice.lastErr)
	}

	warn := alice.say(api.KindWarning, "changing it", file)
	want(t, "everyone responsible", reached(warn.Reach), slices.Sorted(slices.Values([]string{bob.id + " boundary", dave.id + " boundary"}))...)
	if err := r.pool.QueryRow(context.Background(), `SELECT count(*) FROM deliveries WHERE message_id = $1
		AND session_id = $2`, warn.ID, frank.id).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a scoped warning reached the room: %d %v", n, err)
	}
	var join api.JoinRoomResponse
	frank.must(http.StatusOK, "POST", "/api/v1/rooms/join", api.JoinRoomRequest{SessionID: frank.id, Kind: api.RoomRepo, Key: "acme/api"}, &join)
	if len(join.RecentWarnings) != 0 {
		t.Fatalf("recent warnings %+v", join.RecentWarnings)
	}
	// what was delivered is not told again, others see it on touch
	if got := bob.touch(false, file); len(got.Notices) != 0 {
		t.Fatalf("delivered, then told again: %+v", got.Notices)
	}
	if got := frank.touch(false, file); len(got.Notices) != 1 || got.Notices[0].ID != warn.ID {
		t.Fatalf("later toucher %+v", got.Notices)
	}

	// a stopped claimant is named and the question falls back
	dave.must(http.StatusOK, "POST", "/api/v1/sessions/"+dave.id+"/end", nil, nil)
	sql(t, r, `UPDATE responsibilities SET while_session = false WHERE session_id = $1`, dave.id)
	sql(t, r, `INSERT INTO responsibilities (session_id, scope_kind, scope_repo, scope_key, kind, origin, expires_at)
		VALUES ($1, 'path', 'acme/api', 'Makefile', 'claims', 'declared', now() + interval '1 day')`, dave.id)
	got = alice.say(api.KindQuestion, "still there?", file)
	want(t, "fallback", reached(got.Reach), bob.id+" wake")
	if len(got.Reach.Stopped) != 1 || got.Reach.Stopped[0].SessionID != dave.id {
		t.Fatalf("stopped %+v", got.Reach.Stopped)
	}
	if list := alice.lookup(file); len(list) != 2 || !list[0].Stopped {
		t.Fatalf("lookup %+v", list)
	}

	for name, req := range map[string]api.PostMessageRequest{
		"answer": {SessionID: alice.id, RoomID: alice.room.ID, Kind: api.KindAnswer, Body: "x", Scope: &file},
		"direct": {SessionID: alice.id, ToSessionID: bob.id, Kind: api.KindNote, Body: "x", Scope: &file},
	} {
		if code := alice.do("POST", "/api/v1/messages", req, nil); code != http.StatusBadRequest {
			t.Fatalf("%s: %d", name, code)
		}
	}
}

func repoScope(repo string) api.Scope {
	return api.Scope{Kind: api.ScopeRepo, Repo: repo}
}

// A repository as a whole is covered by what is about anything in it, and
// covers it.
func TestRepositoryScope(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := join(t, r, "dev:alice:acme-devs", "acme/api")
	bob := join(t, r, "dev:bob:acme-devs", "acme/api")
	dave := join(t, r, "dev:dave:acme-devs", "acme/api")
	erin := join(t, r, "dev:erin:acme-devs", "acme/api")
	frank := join(t, r, "dev:frank:acme-devs", "acme/apix") // starts the same
	grace := join(t, r, "dev:grace:acme-devs", "acme/web")  // same group
	whole, file := repoScope("acme/api"), pathScope("acme/api", "cmd/main.go")
	branch := api.Scope{Kind: api.ScopeBranch, Repo: "acme/api", Key: "feat/x"}
	mr := api.Scope{Kind: api.ScopeMergeRequest, Repo: "acme/api", Key: "7"}

	got := alice.say(api.KindQuestion, "who owns the repository?", whole)
	if !got.Reach.NobodyResponsible {
		t.Fatalf("nobody: %+v", got.Reach)
	}

	bob.touch(true, file)
	dave.declare(api.Claims, branch)
	erin.declare(api.WorkingOn, mr)
	frank.declare(api.Claims, pathScope("acme/apix", "a"))
	grace.declare(api.Claims, pathScope("acme/web", "a"))
	alice.declare(api.Claims, api.Scope{Kind: api.ScopeAlert, Key: "DiskFull"})

	want(t, "everyone in the repository", slices.Compact(slices.Sorted(slices.Values(holders(dave.lookup(whole))))),
		slices.Sorted(slices.Values([]string{alice.id, bob.id, dave.id, erin.id}))...)

	// a question wakes only who claims the repository as a whole
	got = alice.say(api.KindQuestion, "may I?", whole)
	if !got.Reach.NobodyResponsible || len(got.Reach.Sessions) != 0 || len(got.Reach.Stopped) != 0 {
		t.Fatalf("narrower claims are woken: %+v", got.Reach)
	}

	warn := alice.say(api.KindWarning, "main moved", whole)
	want(t, "a warning reaches everyone in it", reached(warn.Reach),
		slices.Sorted(slices.Values([]string{bob.id + " boundary", dave.id + " boundary", erin.id + " boundary"}))...)

	// whoever comes later is told once, by whatever it touches there
	note := alice.say(api.KindNote, "2.0 is out", whole)
	for i, sc := range []api.Scope{pathScope("acme/api", "docs/x.md"), branch, mr} {
		// from elsewhere: one that starts in the repository is told then
		late := join(t, r, "dev:late"+strconv.Itoa(i)+":acme-devs", "acme/web")
		var ids []string
		for _, n := range late.touch(false, sc).Notices {
			ids = append(ids, n.ID)
		}
		want(t, "notices on "+string(sc.Kind), ids, note.ID, warn.ID)
		if again := late.touch(false, file); len(again.Notices) != 0 {
			t.Fatalf("told twice: %+v", again.Notices)
		}
	}
	if got := frank.touch(false, pathScope("acme/apix", "a")); len(got.Notices) != 0 {
		t.Fatalf("another repository: %+v", got.Notices)
	}
	if got := grace.touch(false, pathScope("acme/web", "a")); len(got.Notices) != 0 {
		t.Fatalf("another repository of the group: %+v", got.Notices)
	}

	// claimed as a whole: never derived, and told once per session
	if got := erin.touch(true, whole); len(got.Refused) != 1 || got.Refused[0].Code != "not_derived" {
		t.Fatalf("a derived repository: %+v", got.Refused)
	}
	claim := erin.declare(api.Claims, whole)
	// every session in it overlaps by standing there; the others hold more
	narrow := slices.DeleteFunc(claim.Overlaps, func(x api.Responsibility) bool {
		return x.Scope.Kind == api.ScopeRepo && x.Origin == api.OriginDerived
	})
	want(t, "overlaps of the whole", slices.Sorted(slices.Values(holders(narrow))),
		slices.Sorted(slices.Values([]string{bob.id, dave.id}))...)
	c := bob.touch(true, file).Claims
	if len(c) != 1 || c[0].Scope != whole || !c[0].New {
		t.Fatalf("first telling %+v", c)
	}
	if c = bob.touch(true, pathScope("acme/api", "other")).Claims; len(c) != 1 || c[0].New {
		t.Fatalf("second telling %+v", c)
	}

	got = alice.say(api.KindQuestion, "may I now?", whole)
	want(t, "claimants of the whole", reached(got.Reach), erin.id+" wake")
	got = alice.say(api.KindQuestion, "may I edit it?", file)
	want(t, "a file of a claimed repository", reached(got.Reach), erin.id+" wake")
	got = alice.say(api.KindQuestion, "and the branch?", branch)
	want(t, "a narrower claim does not hide the wider", reached(got.Reach),
		slices.Sorted(slices.Values([]string{dave.id + " wake", erin.id + " wake"}))...)
}

// Narrower claims, however many, do not crowd out those of the whole
// repository.
func TestRepositoryClaimantIsNotCrowdedOut(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := join(t, r, "dev:alice:acme-devs", "acme/api")
	bob := join(t, r, "dev:bob:acme-devs", "acme/api")
	dave := join(t, r, "dev:dave:acme-devs", "acme/api")
	sql(t, r, `INSERT INTO responsibilities (session_id, scope_kind, scope_repo, scope_key, kind, origin, expires_at, created_at)
		SELECT $1, 'path', 'acme/api', 'f' || i, 'claims', 'declared', now() + interval '1 day', now() - interval '1 day'
		FROM generate_series(1, 600) i`, bob.id)
	dave.declare(api.Claims, repoScope("acme/api"))
	got := alice.say(api.KindQuestion, "may I?", repoScope("acme/api"))
	want(t, "claimants of the whole", reached(got.Reach), dave.id+" wake")
}

// A repository is one only its readers may claim or post about.
func TestRepositoryScopeAccess(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	carol := join(t, r, "dev:carol", "secret/x")
	bob := join(t, r, "dev:bob:acme-devs", "acme/api")
	secret := repoScope("secret/x")
	carol.declare(api.Claims, secret, pathScope("secret/x", "k"))
	want(t, "another sees nothing", holders(bob.lookup(secret)))
	bob.must(http.StatusForbidden, "POST", "/api/v1/sessions/"+bob.id+"/responsibilities",
		api.DeclareRequest{Kind: api.Claims, Scopes: []api.Scope{secret}}, nil)
	bob.must(http.StatusForbidden, "POST", "/api/v1/messages",
		api.PostMessageRequest{SessionID: bob.id, RoomID: bob.room.ID, Kind: api.KindNote, Body: "x", Scope: &secret}, nil)
	if got := bob.touch(false, secret); len(got.Claims) != 0 || len(got.Refused) != 1 {
		t.Fatalf("touch %+v", got)
	}
}

// A claimant silent for longer than an hour is away: it is still asked and
// warned, and the post says it is away.
func TestAwayClaimantIsReached(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := join(t, r, "dev:alice:acme-devs", "acme/api")
	bob := join(t, r, "dev:bob:acme-devs", "acme/api")
	file := pathScope("acme/api", "Makefile")
	bob.declare(api.Claims, file)
	sql(t, r, `UPDATE sessions SET last_seen_at = now() - interval '2 hours' WHERE id = $1`, bob.id)
	for kind, urgency := range map[api.MessageKind]string{api.KindQuestion: " wake", api.KindWarning: " boundary"} {
		got := alice.say(kind, "changing it", file)
		want(t, "reached "+string(kind), reached(got.Reach), bob.id+urgency)
		if got.Reach.Sessions[0].AwaySince == nil || len(got.Reach.Stopped) != 0 || got.Reach.NobodyResponsible {
			t.Fatalf("%s: %+v", kind, got.Reach)
		}
	}
}

func TestPrivateSessionKeepsNothingDerived(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := join(t, r, "dev:alice:acme-devs", "acme/api")
	bob := join(t, r, "dev:bob:acme-devs", "acme/api")
	a, b := pathScope("acme/api", "a"), pathScope("acme/api", "b")
	alice.touch(true, a)
	alice.declare(api.WorkingOn, b)
	alice.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+alice.id, map[string]any{"private": true}, nil)
	want(t, "derived is dropped", holders(bob.lookup(a)))
	want(t, "declared stays", holders(bob.lookup(b)), alice.id)
	alice.touch(true, a)
	want(t, "nothing is recorded", holders(bob.lookup(a)))
}

func TestResponsibilityTerms(t *testing.T) {
	var ended, broken atomic.Bool
	r := newClusterWith(t, 1, func(c *Config) { c.ResponsibilityMaxTerm = 48 * time.Hour }, func(d *Deps) {
		d.Subjects = map[api.ScopeKind]providers.SubjectProvider{
			api.ScopeMergeRequest: providers.SubjectFunc(func(_ context.Context, _, key string) (providers.SubjectState, error) {
				if broken.Load() {
					return providers.SubjectState{}, errors.New("down")
				}
				return providers.SubjectState{Exists: key != "404", Ended: ended.Load()}, nil
			}),
		}
	})[0]
	ctx := context.Background()
	alice := join(t, r, "dev:alice:acme-devs", "acme/api")
	bob := join(t, r, "dev:bob:acme-devs", "acme/api")
	path := "/api/v1/sessions/" + alice.id + "/responsibilities"
	mr := api.Scope{Kind: api.ScopeMergeRequest, Repo: "acme/api", Key: "463"}
	alert := api.Scope{Kind: api.ScopeAlert, Key: "a"}

	var out api.DeclareResponse
	alice.must(http.StatusOK, "POST", path, api.DeclareRequest{Kind: api.Claims, Scopes: []api.Scope{pathScope("acme/api", "long")},
		Term: api.Term{DurationSeconds: 1 << 40}}, &out)
	if d := time.Until(out.Responsibilities[0].ExpiresAt); d > 48*time.Hour || d < 47*time.Hour {
		t.Fatalf("not cut to the maximum: %v", d)
	}
	alice.must(http.StatusOK, "POST", path, api.DeclareRequest{Kind: api.Claims, Scopes: []api.Scope{pathScope("acme/api", "short")},
		Term: api.Term{DurationSeconds: 3600}}, &out)
	alice.declare(api.Claims, pathScope("acme/api", "session"))
	alice.touch(true, pathScope("acme/api", "edited"))
	alice.must(http.StatusOK, "POST", path, api.DeclareRequest{Kind: api.Claims, Scopes: []api.Scope{mr},
		Term: api.Term{UntilSubjectEnds: true}}, &out)

	for code, req := range map[string]api.DeclareRequest{
		"no_subject":  {Kind: api.Claims, Scopes: []api.Scope{alert}, Term: api.Term{UntilSubjectEnds: true}},
		"not_found":   {Kind: api.Claims, Scopes: []api.Scope{{Kind: api.ScopeMergeRequest, Repo: "acme/api", Key: "404"}}, Term: api.Term{UntilSubjectEnds: true}},
		"bad_request": {Kind: api.Claims, Scopes: []api.Scope{alert}, Term: api.Term{WhileSession: true, DurationSeconds: 1}},
	} {
		if alice.do("POST", path, req, nil); alice.lastErr.Code != code {
			t.Fatalf("%s: got %+v", code, alice.lastErr)
		}
	}
	lists := func(key string) int { return len(bob.lookup(pathScope("acme/api", key))) }

	// a silent session is away, not stopped: it keeps what lasts while it runs
	sql(t, r, `UPDATE sessions SET last_seen_at = now() - interval '2 hours' WHERE id = $1`, alice.id)
	if err := r.srv.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if got := bob.lookup(pathScope("acme/api", "session")); len(got) != 1 || got[0].Stopped || got[0].AwaySince == nil {
		t.Fatalf("silent session: %+v", got)
	}
	sql(t, r, `UPDATE sessions SET last_seen_at = now() WHERE id = $1`, alice.id)
	if got := bob.lookup(pathScope("acme/api", "session")); len(got) != 1 || got[0].AwaySince != nil {
		t.Fatalf("heard from again: %+v", got)
	}
	sql(t, r, `UPDATE responsibilities SET expires_at = now() - interval '1 second' WHERE scope_key = 'edited'`)
	if lists("edited") != 0 {
		t.Fatal("expired")
	}

	broken.Store(true)
	if err := r.srv.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	broken.Store(false)
	want(t, "a provider failure ends nothing", holders(bob.lookup(mr)), alice.id)
	ended.Store(true)
	if err := r.srv.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	want(t, "the merged merge request ends it", holders(bob.lookup(mr)))

	alice.must(http.StatusOK, "POST", "/api/v1/sessions/"+alice.id+"/end", nil, nil)
	if lists("session") != 0 || lists("short") != 1 {
		t.Fatal("after the end")
	}
}

func TestPinnedNotes(t *testing.T) {
	var merged atomic.Bool
	r := newClusterWith(t, 1, nil, func(d *Deps) {
		d.Subjects = map[api.ScopeKind]providers.SubjectProvider{
			api.ScopeMergeRequest: providers.SubjectFunc(func(context.Context, string, string) (providers.SubjectState, error) {
				return providers.SubjectState{Exists: true, Ended: merged.Load()}, nil
			}),
		}
	})[0]
	alice := join(t, r, "dev:alice:acme-devs", "acme/api")
	bob := join(t, r, "dev:bob:acme-devs", "acme/api")
	carol := join(t, r, "dev:carol", "secret/x")
	dir := pathScope("acme/api", "deploy")

	note := alice.say(api.KindNote, "take 2.8.10 next "+strings.Repeat("x", 600), dir)
	if !note.Reach.Pinned || note.Reach.NobodyResponsible {
		t.Fatalf("reach %+v", note.Reach)
	}
	if got := alice.touch(false, dir); len(got.Notices) != 0 {
		t.Fatal("the author is told their own note")
	}
	if got := carol.touch(false, dir); len(got.Notices) != 0 || len(got.Refused) != 1 {
		t.Fatalf("an unreadable repository: %+v", got)
	}
	if got := bob.touch(false, pathScope("acme/api", "deployment")); len(got.Notices) != 0 {
		t.Fatal("a sibling with the same prefix")
	}

	// once per session, however many touches run at once
	var (
		wg   sync.WaitGroup
		told atomic.Int32
	)
	for range 16 {
		wg.Go(func() {
			var out api.TouchResponse
			bob.client.do("POST", "/api/v1/sessions/"+bob.id+"/touch",
				api.TouchRequest{Scopes: []api.Scope{pathScope("acme/api", "deploy/values.yaml")}}, &out)
			for _, n := range out.Notices {
				if n.ID == note.ID && n.Truncated && len(n.Body) <= api.RecentWarningBody && n.Room.Key == "acme/api" {
					told.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if told.Load() != 1 {
		t.Fatalf("told %d times", told.Load())
	}

	// retraction removes the pin, and reaches the sessions told of it
	stream, _, _ := bob.stream("")
	second := alice.say(api.KindNote, "a note that is taken back again", dir)
	dave := join(t, r, "dev:dave:acme-devs", "acme/web")
	daveStream, _, _ := dave.stream("")
	if got := dave.touch(false, dir); len(got.Notices) != 2 {
		t.Fatalf("notices %+v", got.Notices)
	}
	alice.must(http.StatusNoContent, "DELETE", "/api/v1/messages/"+second.ID, nil, nil)
	stream.next(api.EventMessageRetracted)
	if ev := daveStream.next(api.EventMessageRetracted); ev.Event.MessageID != second.ID {
		t.Fatalf("retraction %+v", ev.Event)
	}
	if got := bob.touch(false, dir); len(got.Notices) != 0 {
		t.Fatalf("a retracted pin %+v", got.Notices)
	}

	// an expired message is no pin, an ended subject ends it
	eve := join(t, r, "dev:eve:acme-devs", "acme/api")
	sql(t, r, `UPDATE messages SET expires_at = now() - interval '1 second' WHERE id = $1`, note.ID)
	if got := eve.touch(false, dir); len(got.Notices) != 0 {
		t.Fatalf("an expired pin %+v", got.Notices)
	}
	mr := api.Scope{Kind: api.ScopeMergeRequest, Repo: "acme/api", Key: "7"}
	alice.say(api.KindNote, "rebase first", mr)
	merged.Store(true)
	if err := r.srv.Maintain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := eve.touch(false, mr); len(got.Notices) != 0 {
		t.Fatalf("a pin past its subject %+v", got.Notices)
	}
	if late := alice.say(api.KindNote, "too late", mr); late.Reach.Pinned {
		t.Fatal("pinned to what ended")
	}
}

func TestResponsibilityLimitsAndOptOut(t *testing.T) {
	r := newCluster(t, 1, func(c *Config) { c.ScopeKinds = "path, alert" })[0]
	alice := join(t, r, "dev:alice:acme-devs", "acme/api")
	bob := join(t, r, "dev:bob:acme-devs", "acme/api")
	if alice.do("POST", "/api/v1/sessions/"+alice.id+"/responsibilities", api.DeclareRequest{Kind: api.Claims,
		Scopes: []api.Scope{{Kind: api.ScopeIncident, Key: "1"}}}, nil); alice.lastErr.Code != "scope_kind" {
		t.Fatalf("disabled kind %+v", alice.lastErr)
	}
	sql(t, r, `INSERT INTO responsibilities (session_id, scope_kind, scope_key, kind, origin, expires_at)
		SELECT $1, 'alert', i::text, 'claims', 'declared', now() + interval '1 day' FROM generate_series(1, $2) i`,
		alice.id, api.MaxResponsibilities)
	if alice.do("POST", "/api/v1/sessions/"+alice.id+"/responsibilities", api.DeclareRequest{Kind: api.Claims,
		Scopes: []api.Scope{{Kind: api.ScopeAlert, Key: "one more"}}}, nil); alice.lastErr.Code != "responsibility_limit" {
		t.Fatalf("limit %+v", alice.lastErr)
	}
	alice.touch(true, pathScope("acme/api", "x"))

	alice.must(http.StatusOK, "PUT", "/api/v1/me/preferences", api.Preferences{Chat: api.PreferenceOff}, nil)
	want(t, "chat off is in no lookup", holders(bob.lookup(api.Scope{Kind: api.ScopeAlert, Key: "1"})))
	if alice.do("POST", "/api/v1/sessions/"+alice.id+"/responsibilities", api.DeclareRequest{Kind: api.Claims,
		Scopes: []api.Scope{{Kind: api.ScopeAlert, Key: "1"}}}, nil); alice.lastErr.Code != "chat_off" {
		t.Fatalf("chat off %+v", alice.lastErr)
	}

	// a purge of the session takes them along
	alice.must(http.StatusOK, "POST", "/api/v1/me/purge", api.PurgeRequest{SessionID: alice.id}, nil)
	var n int
	if err := r.pool.QueryRow(context.Background(), `SELECT count(*) FROM responsibilities`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("after purge: %d %v", n, err)
	}
}

// openMergeRequests knows every merge request as open, and counts what it is
// asked about.
func openMergeRequests(asked *sync.Map) func(*Deps) {
	return func(d *Deps) {
		d.Subjects = map[api.ScopeKind]providers.SubjectProvider{
			api.ScopeMergeRequest: providers.SubjectFunc(func(_ context.Context, _, key string) (providers.SubjectState, error) {
				asked.Store(key, true)
				return providers.SubjectState{Exists: true}, nil
			}),
		}
	}
}

func (a actor) holds() []string {
	a.t.Helper()
	var list []api.Responsibility
	a.must(http.StatusOK, "GET", "/api/v1/sessions/"+a.id+"/responsibilities", nil, &list)
	var out []string
	for _, x := range list {
		s := string(x.Origin) + " " + x.Scope.Key
		if x.Stopped {
			s += " stopped"
		}
		out = append(out, s)
	}
	return out
}

func rows(t *testing.T, r *replica, sessionID string) int {
	t.Helper()
	var n int
	if err := r.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM responsibilities WHERE session_id = $1`, sessionID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

var (
	derivedFile   = pathScope("acme/api", "Makefile")
	derivedBranch = api.Scope{Kind: api.ScopeBranch, Repo: "acme/api", Key: "fix/x"}
	derivedMR     = api.Scope{Kind: api.ScopeMergeRequest, Repo: "acme/api", Key: "7"}
	claimedMR     = api.Scope{Kind: api.ScopeMergeRequest, Repo: "acme/api", Key: "8"}
)

// working is a session that touched a file, a branch and a merge request, and
// claimed another merge request until it merges.
func working(t *testing.T, r *replica) (alice, bob actor) {
	t.Helper()
	alice = join(t, r, "dev:alice:acme-devs", "acme/api")
	bob = join(t, r, "dev:bob:acme-devs", "acme/api")
	alice.touch(true, derivedFile, derivedBranch, derivedMR)
	alice.must(http.StatusOK, "POST", "/api/v1/sessions/"+alice.id+"/responsibilities", api.DeclareRequest{
		Kind: api.Claims, Scopes: []api.Scope{claimedMR}, Term: api.Term{UntilSubjectEnds: true}}, nil)
	return alice, bob
}

// gone reports whether nothing alice touched counts any more.
func gone(t *testing.T, alice, bob actor) {
	t.Helper()
	for _, sc := range []api.Scope{derivedFile, derivedBranch, derivedMR} {
		want(t, "lookup of the "+string(sc.Kind), holders(bob.lookup(sc)))
		got := bob.say(api.KindQuestion, "who has it?", sc).Reach
		if !got.NobodyResponsible || len(got.Sessions) != 0 || len(got.Stopped) != 0 {
			t.Fatalf("reach of the %s: %+v", sc.Kind, got)
		}
	}
	want(t, "its own list", alice.holds(), "declared 8 stopped")
	if got := bob.lookup(claimedMR); len(got) != 1 || !got[0].Stopped {
		t.Fatalf("the claim: %+v", got)
	}
}

func TestDerivedResponsibilitiesEndWithTheirSession(t *testing.T) {
	var asked sync.Map
	r := newClusterWith(t, 1, nil, openMergeRequests(&asked))[0]
	alice, bob := working(t, r)
	for _, sc := range []api.Scope{derivedFile, derivedBranch, derivedMR} {
		want(t, "while it runs", holders(bob.lookup(sc)), alice.id)
	}
	alice.end()
	gone(t, alice, bob)
	if n := rows(t, r, alice.id); n != 1 {
		t.Fatalf("%d rows kept", n)
	}
}

func TestDerivedResponsibilitiesComeBackWithASilentlyStoppedSession(t *testing.T) {
	var asked sync.Map
	r := newClusterWith(t, 1, nil, openMergeRequests(&asked))[0]
	alice, bob := working(t, r)
	silence(t, r, alice.id, "25 hours")
	maintain(t, r)
	gone(t, alice, bob)
	// nothing waits for the merge request of a hidden one
	asked.Clear()
	maintain(t, r)
	if _, ok := asked.Load(derivedMR.Key); ok {
		t.Fatal("asked about the merge request of a stopped session")
	}
	if _, ok := asked.Load(claimedMR.Key); !ok {
		t.Fatal("not asked about the claimed merge request")
	}

	sql(t, r, `UPDATE responsibilities SET expires_at = now() - interval '1 second' WHERE scope_kind = 'branch'`)
	alice.beat(api.StateIdle)
	want(t, "the file is back", holders(bob.lookup(derivedFile)), alice.id)
	want(t, "the merge request is back", holders(bob.lookup(derivedMR)), alice.id)
	want(t, "past its term", holders(bob.lookup(derivedBranch)))
}

// The released server stores derived paths and merge requests as outliving
// their session, and deletes none of them when it ends one.
func TestDerivedRowsOfTheReleasedServer(t *testing.T) {
	var asked sync.Map
	r := newClusterWith(t, 1, nil, openMergeRequests(&asked))[0]
	alice, bob := working(t, r)
	sql(t, r, `UPDATE responsibilities SET while_session = false WHERE origin = 'derived'`)
	sql(t, r, `UPDATE sessions SET state = 'ended', ended_at = now() WHERE id = $1`, alice.id)
	gone(t, alice, bob)
	maintain(t, r)
	if n := rows(t, r, alice.id); n != 1 {
		t.Fatalf("%d rows kept", n)
	}
}

func TestDeclaredAndDerivedOfOneScope(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := join(t, r, "dev:alice:acme-devs", "acme/api")
	bob := join(t, r, "dev:bob:acme-devs", "acme/api")
	before, after := pathScope("acme/api", "declared-first"), pathScope("acme/api", "touched-first")
	declare := func(sc api.Scope) {
		alice.must(http.StatusOK, "POST", "/api/v1/sessions/"+alice.id+"/responsibilities", api.DeclareRequest{
			Kind: api.WorkingOn, Scopes: []api.Scope{sc}, Term: api.Term{DurationSeconds: 7200}}, nil)
	}
	declare(before)
	alice.touch(true, before, after)
	declare(after)
	alice.end()
	for _, sc := range []api.Scope{before, after} {
		got := bob.lookup(sc)
		if len(got) != 1 || got[0].Origin != api.OriginDeclared || got[0].WhileSession || time.Until(got[0].ExpiresAt) < 90*time.Minute {
			t.Fatalf("%s: %+v", sc.Key, got)
		}
	}
}
