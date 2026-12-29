package server

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// history returns a scope's history as the lookup answers it.
func (a actor) history(sc api.Scope, extra ...string) *api.ScopeHistory {
	a.t.Helper()
	q := url.Values{"kind": {string(sc.Kind)}, "repo": {sc.Repo}, "key": {sc.Key}, "history": {"1"}, "session": {a.id}}
	for i := 0; i+1 < len(extra); i += 2 {
		q.Set(extra[i], extra[i+1])
	}
	var out api.ScopeLookup
	a.must(http.StatusOK, "GET", "/api/v1/responsibilities?"+q.Encode(), nil, &out)
	return out.History
}

func noticeBodies(list []api.ScopeNotice) []string {
	var out []string
	for _, m := range list {
		out = append(out, m.Body)
	}
	return out
}

// pastHolders are the sessions that held a scope before, sorted.
func pastHolders(h *api.ScopeHistory) []string {
	var out []string
	for _, p := range h.HeldBefore {
		out = append(out, p.Holder.SessionID)
	}
	slices.Sort(out)
	return out
}

func sorted(ids ...string) []string {
	slices.Sort(ids)
	return ids
}

func TestScopeHistoryMessages(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	carol := startActor(t, r, "dev:carol", "secret/x")
	erin := startActor(t, r, "dev:erin:acme-devs", "secret/x")
	whole, dir, file := repoScope("acme/api"), pathScope("acme/api", "ci"), pathScope("acme/api", "ci/a.yml")
	branch := api.Scope{Kind: api.ScopeBranch, Repo: "acme/api", Key: "feat/x"}

	alice.say(api.KindNote, "on the repository", whole)
	alice.say(api.KindWarning, "on the directory", dir)
	alice.say(api.KindQuestion, "on the file", file)
	alice.say(api.KindNote, "on a sibling", pathScope("acme/api", "ci2"))
	alice.say(api.KindNote, "on the branch", branch)
	gone := alice.say(api.KindNote, "deleted", file)
	alice.must(http.StatusNoContent, "DELETE", "/api/v1/messages/"+gone.ID, nil, nil)
	// about this repository, but in a room bob may not read
	postedElsewhere(t, r, "secret/x", "erin", api.KindNote, "in the secret room", file)

	all := []string{"on the branch", "on a sibling", "on the file", "on the directory", "on the repository"}
	want(t, "a repository, with everything in it", noticeBodies(bob.history(whole).Messages), all...)
	want(t, "a directory, with what is below and what covers it", noticeBodies(bob.history(dir).Messages),
		"on the file", "on the directory", "on the repository")
	want(t, "a file", noticeBodies(bob.history(file).Messages), "on the file", "on the directory", "on the repository")
	want(t, "a branch", noticeBodies(bob.history(branch).Messages), "on the branch", "on the repository")
	want(t, "who reads the other room too", noticeBodies(erin.history(file).Messages),
		"in the secret room", "on the file", "on the directory", "on the repository")
	if m := bob.history(file).Messages[0]; m.Author.SessionID != alice.id {
		t.Fatalf("message %+v", m)
	}

	// pages hold only what the caller reads, however much is hidden between
	r.srv.scopePage = 2
	for range 3 {
		postedElsewhere(t, r, "secret/x", "erin", api.KindNote, "more in the secret room", file)
	}
	var got []string
	before := ""
	for range 5 {
		h := bob.history(whole, "before", before)
		if len(h.Messages) != 2 && h.NextBefore != 0 {
			t.Fatalf("a short page that names a next one: %+v", h)
		}
		got = append(got, noticeBodies(h.Messages)...)
		if h.NextBefore == 0 {
			break
		}
		before = strconv.FormatInt(h.NextBefore, 10)
	}
	want(t, "all pages", got, all...)
	if h := bob.history(file, "before", "1"); len(h.Messages) != 0 || h.NextBefore != 0 {
		t.Fatalf("past the end: %+v", h)
	}

	// none for who does not read the repository or ticket, and none for a
	// kind no provider knows
	alert := api.Scope{Kind: api.ScopeAlert, Key: "DiskFull"}
	alice.say(api.KindNote, "about the alert", alert)
	for _, sc := range []api.Scope{pathScope("secret/x", "k"), alert} {
		if h := bob.history(sc); h != nil {
			t.Fatalf("%s: %+v", sc.Kind, h)
		}
	}
	ticket := api.Scope{Kind: api.ScopeTicket, Key: "SEC-1"}
	carol.declare(api.Claims, ticket)
	carol.say(api.KindNote, "about the ticket", ticket)
	// without a session, as in the web UI, only the ticket's room opens it
	if h := bob.history(ticket, "session", ""); h != nil {
		t.Fatalf("a ticket of another repository: %+v", h)
	}
	// with one, its repository does, as for the lookup; the messages stay
	// in their rooms
	if h := bob.history(ticket); h == nil || len(h.Messages) != 0 {
		t.Fatalf("messages of another room: %+v", h)
	}
	want(t, "a reader of the ticket", noticeBodies(erin.history(ticket).Messages), "about the ticket")

	// without history=1 the lookup is as before
	var plain api.ScopeLookup
	q := url.Values{"kind": {"path"}, "repo": {"acme/api"}, "key": {"ci/a.yml"}}
	bob.must(http.StatusOK, "GET", "/api/v1/responsibilities?"+q.Encode(), nil, &plain)
	if plain.History != nil {
		t.Fatalf("unasked %+v", plain.History)
	}
	// the overview leaves out what it shows as pinned
	var over api.ResponsibilityOverview
	q = url.Values{"kind": {"path"}, "repo": {"acme/api"}, "key": {"ci/a.yml"}}
	r.srv.scopePage = 50
	bob.must(http.StatusOK, "GET", "/api/v1/responsibilities/overview?"+q.Encode(), nil, &over)
	var pinned []string
	for _, p := range over.Pins {
		pinned = append(pinned, p.Body)
	}
	want(t, "pins", pinned, "on the directory", "on the repository")
	want(t, "the rest", noticeBodies(over.History.Messages), "on the file")
}

func TestScopeHeldBefore(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	ctx := context.Background()
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	dave := startActor(t, r, "dev:dave:acme-devs", "acme/api")
	file, dir := pathScope("acme/api", "ci/a.yml"), pathScope("acme/api", "ci")

	release := func(a actor, sc api.Scope) {
		t.Helper()
		for _, x := range a.declare(api.Claims, sc).Responsibilities {
			a.must(http.StatusNoContent, "DELETE", "/api/v1/sessions/"+a.id+"/responsibilities/"+x.ID, nil, nil)
		}
	}
	bob.touch(true, file)
	dave.declare(api.Claims, file)
	want(t, "nobody gave it up yet", pastHolders(alice.history(file)))

	sql(t, r, `UPDATE responsibilities SET expires_at = now() - interval '1 second' WHERE session_id = $1 AND scope_kind = 'path'`, bob.id)
	if err := r.srv.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	h := alice.history(file)
	want(t, "an expired one", pastHolders(h), bob.id)
	if p := h.HeldBefore[0]; p.Scope != file || p.Kind != api.WorkingOn || p.Until.IsZero() || !p.SessionReadable {
		t.Fatalf("past %+v", p)
	}
	// it is no longer held, by any reading of the table
	want(t, "current", holders(alice.lookup(file)), dave.id)
	want(t, "the directory, from below", pastHolders(alice.history(dir)), bob.id)

	release(dave, file)
	dave.end()
	want(t, "released", pastHolders(alice.history(file)), sorted(bob.id, dave.id)...)
	// who holds it again holds it now
	bob.touch(true, file)
	want(t, "held again", pastHolders(alice.history(file)), dave.id)
	bob.end()
	want(t, "ended", pastHolders(alice.history(file)), sorted(bob.id, dave.id)...)

	// one line for a session however much it held
	whole := alice.history(repoScope("acme/api"))
	want(t, "the repository", pastHolders(whole), sorted(bob.id, dave.id)...)

	// a session that becomes private leaves no trace, also once public again
	release(alice, file)
	for _, private := range []bool{true, false} {
		alice.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+alice.id, map[string]any{"private": private}, nil)
		want(t, "after private="+strconv.FormatBool(private), pastHolders(bob.history(file)), sorted(bob.id, dave.id)...)
	}
	// nor does one that is private
	carol := startActor(t, r, "dev:erin:acme-devs", "acme/api")
	carol.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+carol.id, map[string]any{"private": true}, nil)
	release(carol, file)
	want(t, "private", pastHolders(bob.history(file)), sorted(bob.id, dave.id)...)

	// deleted memory leaves none
	dave.must(http.StatusNoContent, "DELETE", "/api/v1/sessions/"+dave.id+"/transcript", nil, nil)
	want(t, "after its transcript is deleted", pastHolders(alice.history(file)), bob.id)
	bob.must(http.StatusOK, "POST", "/api/v1/me/purge", api.PurgeRequest{SessionID: bob.id}, nil)
	want(t, "after a purge", pastHolders(alice.history(file)))

	// a server without the history, during a rolling update, records none:
	// it would not forget it on a purge
	frank := startActor(t, r, "dev:frank:acme-devs", "acme/api")
	frank.declare(api.Claims, file)
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	for _, q := range []string{`RESET barcamp.keeps_history`, `DELETE FROM responsibilities`, `SET barcamp.keeps_history = on`} {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	want(t, "deleted by an older server", pastHolders(alice.history(file)))

	// and it is kept no longer than a responsibility may last
	grace := startActor(t, r, "dev:grace:acme-devs", "acme/api")
	release(grace, file)
	want(t, "recorded", pastHolders(alice.history(file)), grace.id)
	sql(t, r, `UPDATE past_responsibilities SET ended_at = now() - interval '31 days'`)
	if err := r.srv.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM past_responsibilities`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("kept %d %v", n, err)
	}
}
