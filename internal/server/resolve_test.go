package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/providers"
)

// spelling is the static provider, matching repositories without regard to
// case as GitLab does.
type spelling struct{ providers.AccessProvider }

func (s spelling) CanRead(ctx context.Context, subject providers.Subject, repo string) (bool, error) {
	return s.AccessProvider.CanRead(ctx, subject, strings.ToLower(repo))
}

func (s spelling) RepoSpelling(_ context.Context, repo string) (string, error) {
	return strings.ToLower(repo), nil
}

// fakeTickets knows PROJ-1 and, done, PROJ-2.
type fakeTickets struct{ down *atomic.Bool }

func (fakeTickets) KeyPattern() *regexp.Regexp {
	return regexp.MustCompile(providers.DefaultKeyPattern)
}

func (f fakeTickets) Lookup(_ context.Context, key string) (providers.Task, error) {
	if f.down.Load() {
		return providers.Task{}, errors.New("down")
	}
	return providers.Task{Exists: key == "PROJ-1" || key == "PROJ-2", Done: key == "PROJ-2"}, nil
}

// fakeSubjects has the keys of every repository, and gone ones.
type fakeSubjects struct {
	down       *atomic.Bool
	keys, gone []string
}

func (f fakeSubjects) Subject(_ context.Context, _, key string) (providers.SubjectState, error) {
	if f.down.Load() {
		return providers.SubjectState{}, errors.New("down")
	}
	return providers.SubjectState{Exists: slices.Contains(f.keys, key)}, nil
}

func (f fakeSubjects) Keys(context.Context, string, string) ([]string, error) { return f.keys, nil }

func (f fakeSubjects) Existed(_ context.Context, _, key string) (bool, error) {
	return slices.Contains(f.gone, key), nil
}

func resolvingCluster(t *testing.T) (*replica, *atomic.Bool) {
	t.Helper()
	down := &atomic.Bool{}
	r := newClusterWith(t, 1, nil, func(d *Deps) {
		d.Access = spelling{d.Access}
		d.Tasks = fakeTickets{down}
		d.Subjects = map[api.ScopeKind]providers.SubjectProvider{
			api.ScopeBranch:       fakeSubjects{down, []string{"main", "feat/login"}, []string{"feat/merged"}},
			api.ScopeMergeRequest: fakeSubjects{down, []string{"12"}, nil},
		}
	})[0]
	return r, down
}

// whoIs is barcamp_who's request; checks and local are what a new client says
// of a branch.
func (a actor) whoIs(sc api.Scope, extra ...string) (int, api.ScopeLookup) {
	a.t.Helper()
	q := url.Values{"kind": {string(sc.Kind)}, "repo": {sc.Repo}, "key": {sc.Key}, "session": {a.id}}
	for _, name := range extra {
		q.Set(name, "1")
	}
	var out api.ScopeLookup
	return a.do("GET", "/api/v1/responsibilities?"+q.Encode(), nil, &out), out
}

func (a actor) refused(want int, method, path string, body any, parts ...string) {
	a.t.Helper()
	a.must(want, method, path, body, nil)
	for _, p := range parts {
		if !strings.Contains(a.lastErr.Message, p) {
			a.t.Fatalf("%q lacks %q", a.lastErr.Message, p)
		}
	}
}

func branch(key string) api.Scope {
	return api.Scope{Kind: api.ScopeBranch, Repo: "acme/api", Key: key}
}

func ticket(key string) api.Scope { return api.Scope{Kind: api.ScopeTicket, Key: key} }

func TestScopesAreResolved(t *testing.T) {
	r, _ := resolvingCluster(t)
	alice, bob := startActor(t, r, "dev:alice:acme-devs", "acme/api"), startActor(t, r, "dev:bob:acme-devs", "acme/api")
	declare := "/api/v1/sessions/" + alice.id + "/responsibilities"
	declaring := func(sc api.Scope) api.DeclareRequest {
		return api.DeclareRequest{Kind: api.Claims, Scopes: []api.Scope{sc}}
	}

	// one spelling of a repository and of a ticket
	got := alice.declare(api.Claims, pathScope("Acme/API", "ci"), pathScope("acme/api", "ci"), ticket("proj-1"))
	var stored []api.Scope
	for _, x := range got.Responsibilities {
		stored = append(stored, x.Scope)
	}
	if len(stored) != 2 || !slices.Contains(stored, pathScope("acme/api", "ci")) || !slices.Contains(stored, ticket("PROJ-1")) {
		t.Fatalf("stored %+v", stored)
	}
	if status, out := bob.whoIs(pathScope("ACME/api", "ci/a.yml")); status != http.StatusOK || out.Scope == nil || out.Scope.Repo != "acme/api" || len(out.Responsibilities) != 1 {
		t.Fatalf("who: %d %+v", status, out)
	}

	// what the provider does not know is refused, naming the closest
	mr := api.Scope{Kind: api.ScopeMergeRequest, Repo: "acme/api", Key: "21"}
	alice.refused(http.StatusNotFound, "POST", declare, declaring(mr), "merge_request", "closest match is merge_request:acme/api:12")
	alice.refused(http.StatusNotFound, "POST", "/api/v1/messages", api.PostMessageRequest{SessionID: alice.id, Kind: api.KindNote, Body: "x", Scope: &mr}, "closest match")
	if status, _ := bob.whoIs(mr); status != http.StatusNotFound {
		t.Fatalf("who of an unknown merge request: %d", status)
	}
	if status, out := bob.whoIs(api.Scope{Kind: api.ScopeMergeRequest, Repo: "acme/api", Key: "012"}); status != http.StatusOK || out.Scope.Key != "12" {
		t.Fatalf("leading zero: %d %+v", status, out)
	}
	alice.refused(http.StatusNotFound, "POST", "/api/v1/messages", api.PostMessageRequest{SessionID: alice.id, Kind: api.KindNote, Body: "x", Scope: &api.Scope{Kind: api.ScopeTicket, Key: "PROJ-9"}}, "does not know this ticket")
	if status, _ := bob.whoIs(ticket("PROJ-9")); status != http.StatusNotFound {
		t.Fatalf("who of an unknown ticket: %d", status)
	}
	alice.declare(api.Claims, ticket("PROJ-1"))
	alice.refused(http.StatusNotFound, "POST", declare, declaring(ticket("PROJ-9")), "closest match is ticket:PROJ-1")
	// a done ticket and a merged branch exist
	for _, sc := range []api.Scope{ticket("PROJ-2"), branch("feat/merged")} {
		if status, _ := bob.whoIs(sc, "checks"); status != http.StatusOK {
			t.Fatalf("who of ended %+v: %d", sc, status)
		}
		// nothing is posted about a done ticket
		if sc.Kind == api.ScopeBranch {
			alice.say(api.KindWarning, "gone", sc)
		}
	}

	// branches: the name is case-sensitive, and only a caller that looked in
	// its checkout has one refused that nothing knows
	if status, _ := bob.whoIs(branch("Feat/Login"), "checks"); status != http.StatusNotFound || !strings.Contains(bob.lastErr.Message, "branch:acme/api:feat/login") {
		t.Fatalf("case: %d %q", status, bob.lastErr.Message)
	}
	if status, _ := bob.whoIs(branch("feat/mine"), "checks", "local"); status != http.StatusOK {
		t.Fatalf("local branch: %d", status)
	}
	if status, _ := bob.whoIs(branch("feat/mine"), "checks"); status != http.StatusNotFound {
		t.Fatalf("a branch nobody has: %d", status)
	}
	// an older helper declares its unpushed branch, and then others know it
	alice.declare(api.Claims, branch("feat/mine"))
	if status, out := bob.whoIs(branch("feat/mine"), "checks"); status != http.StatusOK || len(out.Responsibilities) != 1 {
		t.Fatalf("a held branch: %d %+v", status, out)
	}
}

func TestScopesDuringAProviderOutage(t *testing.T) {
	r, down := resolvingCluster(t)
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	down.Store(true)
	mr := api.Scope{Kind: api.ScopeMergeRequest, Repo: "acme/api", Key: "99"}
	for _, sc := range []api.Scope{ticket("PROJ-9"), mr, branch("anything")} {
		status, out := alice.whoIs(sc, "checks")
		if status != http.StatusOK || !out.Unverified {
			t.Fatalf("who %+v: %d %+v", sc, status, out)
		}
		// a post about a ticket needs its provider
		if sc.Kind != api.ScopeTicket {
			alice.say(api.KindWarning, "careful", sc)
		}
		alice.declare(api.Claims, sc)
	}
	// the form is still checked
	if status, _ := alice.whoIs(ticket("nonsense")); status != http.StatusBadRequest {
		t.Fatalf("form: %d", status)
	}
}

// What a caller may not read is refused as what does not exist, and no
// suggestion names it.
func TestScopeRefusalsRevealNothing(t *testing.T) {
	r, _ := resolvingCluster(t)
	carol := startActor(t, r, "dev:carol", "secret/vault")
	carol.declare(api.Claims, api.Scope{Kind: api.ScopeBranch, Repo: "secret/vault", Key: "main"}, pathScope("secret/vault", "key"))
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	declare := "/api/v1/sessions/" + alice.id + "/responsibilities"
	answer := func(repo string) string {
		t.Helper()
		sc := pathScope(repo, "key")
		alice.must(http.StatusForbidden, "POST", declare, api.DeclareRequest{Kind: api.Claims, Scopes: []api.Scope{sc}}, nil)
		declared := alice.lastErr.Message
		alice.must(http.StatusForbidden, "POST", "/api/v1/messages", api.PostMessageRequest{SessionID: alice.id, Kind: api.KindNote, Body: "x", Scope: &sc}, nil)
		posted := alice.lastErr.Message
		status, _ := alice.whoIs(api.Scope{Kind: api.ScopeRepo, Repo: repo}, "checks")
		if status != http.StatusForbidden || declared != posted || posted != alice.lastErr.Message {
			t.Fatalf("%s: %d %q %q %q", repo, status, declared, posted, alice.lastErr.Message)
		}
		return declared
	}
	// carol's, which alice may not read, and one that does not exist
	if there, not := answer("secret/vault"), answer("secret/vaulx"); there != not || strings.Contains(there, "did you mean") {
		t.Fatalf("there %q, not %q", there, not)
	}
	// her own is named
	if got := answer("other/api"); strings.Contains(got, "did you mean") {
		t.Fatalf("far: %q", got)
	}
	if got := answer("acm/api"); !strings.Contains(got, "did you mean acme/api?") {
		t.Fatalf("near: %q", got)
	}

	// a ticket whose room the caller may not join answers as before, known
	// or not
	dave := startActor(t, r, "dev:dave", "none/none")
	for _, key := range []string{"PROJ-1", "PROJ-9"} {
		if status, out := dave.whoIs(ticket(key)); status != http.StatusOK || out.Unverified || len(out.Responsibilities) != 0 {
			t.Fatalf("%s: %d %+v", key, status, out)
		}
	}
}

// Every held branch is suggested, not one of a repository's responsibilities.
func TestSuggestionsNameAnyHeldBranch(t *testing.T) {
	r, _ := resolvingCluster(t)
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	names := []string{"fix/parser-crash", "feat/dark-mode", "chore/bump-deps", "spike/new-cache"}
	alice.declare(api.Claims, pathScope("acme/api", "a.go"), pathScope("acme/api", "b.go"), pathScope("acme/api", "c.go"))
	for _, name := range names {
		alice.declare(api.Claims, branch(name))
	}
	for _, name := range names {
		status, _ := alice.whoIs(branch(name[:len(name)-1]), "checks")
		if status != http.StatusNotFound || !strings.Contains(alice.lastErr.Message, "closest match is branch:acme/api:"+name) {
			t.Errorf("%s: %d %q", name, status, alice.lastErr.Message)
		}
	}
}

// Nobody reads why a touch was refused, so it looks for no suggestion.
func TestRefusedTouchSuggestsNothing(t *testing.T) {
	r, _ := resolvingCluster(t)
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	alice.declare(api.Claims, ticket("PROJ-1"))
	got := alice.touch(false, pathScope("acm/api", "a.go"), ticket("PROJ-9"))
	want(t, "reasons", []string{got.Refused[0].Reason, got.Refused[1].Reason},
		"you may not read this repository", "the provider does not know this ticket")
}
