package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/scan"
)

// registerWorkingOn registers a session that works on something in a
// repository.
func (c *client) registerWorkingOn(harnessID, repo, workingOn string) api.RegisterSessionResponse {
	c.t.Helper()
	var res api.RegisterSessionResponse
	c.must(http.StatusOK, "POST", "/api/v1/sessions", api.RegisterSessionRequest{
		Harness: api.HarnessClaudeCode, HarnessSessionID: harnessID, Repo: repo,
		Attributes: []api.Attribute{{Name: "branch", Value: "feat/" + harnessID}, {Name: "working_on", Value: workingOn}},
	}, &res)
	return res
}

func inboxIDs(in api.Inbox) []string {
	var out []string
	for _, it := range in.Items {
		out = append(out, it.ID)
	}
	return out
}

func TestInbox(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	bob := r.client(t, "dev:bob:acme-devs")
	carol := r.client(t, "dev:carol:acme-devs")
	aRes := alice.registerWorkingOn("a1", "acme/api", "Rate limiter")
	bRes := bob.registerWorkingOn("b1", "acme/api", "Metrics for rejected requests")
	cRes := carol.registerWorkingOn("c1", "secret/vault", "Vault rotation")
	a, b := aRes.Session.ID, bRes.Session.ID

	ask := func(c *client, req api.PostMessageRequest) api.Message {
		t.Helper()
		if req.Kind == "" {
			req.Kind = api.KindQuestion
		}
		return c.post(req)
	}
	direct := ask(bob, api.PostMessageRequest{SessionID: b, ToSessionID: a, Body: "Is the limiter per key?"})
	mentionSession := ask(bob, api.PostMessageRequest{SessionID: b, Scope: new(repoScope("acme/api")), Body: "Who owns refill?", Mentions: []string{a}})
	mentionPerson := ask(bob, api.PostMessageRequest{SessionID: b, Scope: new(repoScope("acme/api")), Body: "Alice, rate or burst?", Mentions: []string{a}})
	ask(bob, api.PostMessageRequest{SessionID: b, Scope: new(repoScope("acme/api")), Body: "Anyone on metrics?"})                             // asks nobody
	ask(bob, api.PostMessageRequest{SessionID: b, Scope: new(repoScope("acme/api")), Kind: api.KindNote, Body: "fyi", Mentions: []string{a}}) // not a question
	ask(alice, api.PostMessageRequest{SessionID: a, Scope: new(repoScope("acme/api")), Body: "Bob, why?", Mentions: []string{b}})             // asks bob
	// a session nobody else may tell of cannot mention alice
	carol.must(http.StatusNotFound, "POST", "/api/v1/messages", api.PostMessageRequest{SessionID: cRes.Session.ID, Scope: new(repoScope("secret/vault")),
		Kind: api.KindQuestion, Body: "Alice, the vault key?", Mentions: []string{a}}, nil)
	vaultNote := carol.post(api.PostMessageRequest{SessionID: cRes.Session.ID, Scope: new(repoScope("secret/vault")), Kind: api.KindNote, Body: "vault"})
	// a question inside a thread is answered in that thread
	inThread := ask(bob, api.PostMessageRequest{SessionID: b, ThreadID: mentionPerson.ID, Body: "And the window?",
		Mentions: []string{a}})

	var in api.Inbox
	alice.must(http.StatusOK, "GET", "/api/v1/me/inbox", nil, &in)
	want := []string{inThread.ID, mentionPerson.ID, mentionSession.ID, direct.ID}
	if got := inboxIDs(in); !slices.Equal(got, want) || in.Count != 4 {
		t.Fatalf("inbox %v (count %d), want %v", got, in.Count, want)
	}
	first := in.Items[3]
	if first.Type != api.InboxQuestion || first.Body != "Is the limiter per key?" || first.ToSessionID != a ||
		first.ThreadID != direct.ID || !first.Direct || first.About != nil ||
		first.Author.Person != "bob" || first.Author.SessionID != b || first.Author.SessionName != "Metrics for rejected requests" {
		t.Fatalf("direct question item %+v", first)
	}
	if it := in.Items[0]; it.ThreadID != mentionPerson.ID || it.About == nil || it.About.Repo != "acme/api" {
		t.Fatalf("question in a thread %+v", it)
	}
	var bobs api.Inbox
	bob.must(http.StatusOK, "GET", "/api/v1/me/inbox", nil, &bobs)
	if len(bobs.Items) != 1 || bobs.Items[0].Body != "Bob, why?" || bobs.Items[0].Author.SessionName != "Rate limiter" {
		t.Fatalf("bob's inbox %+v", bobs)
	}

	// A note in the thread keeps a question; an answer by alice or one of
	// her sessions removes it, and so do dismissing and deleting.
	alice.fixturePost(api.PostMessageRequest{ThreadID: mentionSession.ID, Kind: api.KindNote, Body: "looking"})
	bob.post(api.PostMessageRequest{SessionID: b, ThreadID: inThread.ID, Kind: api.KindAnswer, Body: "not alice"})
	alice.post(api.PostMessageRequest{SessionID: a, ToSessionID: b, ThreadID: direct.ID, Kind: api.KindAnswer, Body: "per key"})
	alice.fixturePost(api.PostMessageRequest{ThreadID: mentionPerson.ID, Kind: api.KindAnswer, Body: "rate"})
	alice.must(http.StatusOK, "GET", "/api/v1/me/inbox", nil, &in)
	// alice's answer in the thread came after both of its questions
	if got := inboxIDs(in); !slices.Equal(got, []string{mentionSession.ID}) {
		t.Fatalf("after answers %v", got)
	}
	alice.must(http.StatusNoContent, "POST", "/api/v1/me/inbox/"+mentionSession.ID+"/dismiss", nil, nil)
	alice.must(http.StatusNoContent, "POST", "/api/v1/me/inbox/"+mentionSession.ID+"/dismiss", nil, nil)
	alice.must(http.StatusOK, "GET", "/api/v1/me/inbox", nil, &in)
	if len(in.Items) != 0 || in.Count != 0 {
		t.Fatalf("emptied inbox %+v", in)
	}
	deleted := ask(bob, api.PostMessageRequest{SessionID: b, ToSessionID: a, Body: "Gone soon?"})
	bob.must(http.StatusNoContent, "DELETE", "/api/v1/messages/"+deleted.ID, nil, nil)
	alice.must(http.StatusOK, "GET", "/api/v1/me/inbox", nil, &in)
	if len(in.Items) != 0 {
		t.Fatalf("a deleted question stays %+v", in)
	}
	// Dismissing is for questions alice may read.
	alice.must(http.StatusNotFound, "POST", "/api/v1/me/inbox/00000000-0000-0000-0000-000000000000/dismiss", nil, nil)
	alice.must(http.StatusNotFound, "POST", "/api/v1/me/inbox/"+vaultNote.ID+"/dismiss", nil, nil)
	alice.must(http.StatusBadRequest, "POST", "/api/v1/me/inbox/"+api.HeldTurnID(a, 1)+"/dismiss", nil, nil)
	// Bob's dismissal does not touch alice's inbox.
	again := ask(bob, api.PostMessageRequest{SessionID: b, ToSessionID: a, Body: "Still per key?"})
	bob.must(http.StatusNoContent, "POST", "/api/v1/me/inbox/"+again.ID+"/dismiss", nil, nil)
	alice.must(http.StatusOK, "GET", "/api/v1/me/inbox", nil, &in)
	if got := inboxIDs(in); !slices.Equal(got, []string{again.ID}) {
		t.Fatalf("after bob's dismissal %v", got)
	}
}

func TestInboxHeldTurnsAndEvents(t *testing.T) {
	scanner, err := scan.NewCommand(writeFakeScanner(t), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	r := newClusterWith(t, 1, nil, func(d *Deps) { d.Scanner = scanner })[0]
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go r.srv.scanLoop(ctx)

	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	bob := r.client(t, "dev:bob:acme-devs").enrol("desk")
	aRes := alice.registerWorkingOn("a1", "acme/api", "Rate limiter")
	bRes := bob.registerWorkingOn("b1", "acme/api", "Metrics")
	a, b := aRes.Session.ID, bRes.Session.ID
	st, _, _ := alice.stream("")
	bst, _, _ := bob.stream("")

	countOf := func(ev sseEvent) int {
		t.Helper()
		if ev.Event.Count == nil {
			t.Fatalf("inbox.changed without count: %+v", ev.Event)
		}
		return *ev.Event.Count
	}

	q := bob.post(api.PostMessageRequest{SessionID: b, ToSessionID: a, Kind: api.KindQuestion, Body: "per key?"})
	if n := countOf(st.next(api.EventInboxChanged)); n != 1 {
		t.Fatalf("count after a question %d", n)
	}
	bst.none(api.EventInboxChanged, 200*time.Millisecond)

	alice.must(http.StatusNoContent, "PUT", turnPath(a, 1), turnBody(1, te("x", "deploy notes FAKE-SECRET")), nil)
	if n := countOf(st.next(api.EventInboxChanged)); n != 2 {
		t.Fatalf("count after a held turn %d", n)
	}
	var in api.Inbox
	alice.must(http.StatusOK, "GET", "/api/v1/me/inbox", nil, &in)
	if len(in.Items) != 2 {
		t.Fatalf("inbox %+v", in)
	}
	held := in.Items[0]
	if held.Type != api.InboxHeldTurn || held.ID != api.HeldTurnID(a, 1) || held.SessionID != a || held.TurnSeq != 1 ||
		!slices.Equal(held.Rules, []string{"Fake"}) || held.Author.SessionName != "Rate limiter" || held.About != nil {
		t.Fatalf("held turn %+v", held)
	}
	// Bob reads the session but never sees alice's held turn.
	var bobs api.Inbox
	bob.must(http.StatusOK, "GET", "/api/v1/me/inbox", nil, &bobs)
	if len(bobs.Items) != 0 {
		t.Fatalf("bob's inbox %+v", bobs)
	}

	alice.must(http.StatusNoContent, "POST", turnPath(a, 1)+"/release", nil, nil)
	if n := countOf(st.next(api.EventInboxChanged)); n != 1 {
		t.Fatalf("count after release %d", n)
	}
	alice.post(api.PostMessageRequest{SessionID: a, ToSessionID: b, ThreadID: q.ID, Kind: api.KindAnswer, Body: "yes"})
	if n := countOf(st.next(api.EventInboxChanged)); n != 0 {
		t.Fatalf("count after the answer %d", n)
	}

	q2 := bob.post(api.PostMessageRequest{SessionID: b, ToSessionID: a, Kind: api.KindQuestion, Body: "and burst?"})
	st.next(api.EventInboxChanged)
	alice.must(http.StatusNoContent, "POST", "/api/v1/me/inbox/"+q2.ID+"/dismiss", nil, nil)
	if n := countOf(st.next(api.EventInboxChanged)); n != 0 {
		t.Fatalf("count after dismissal %d", n)
	}
	q3 := bob.post(api.PostMessageRequest{SessionID: b, ToSessionID: a, Kind: api.KindQuestion, Body: "window?"})
	st.next(api.EventInboxChanged)
	bob.must(http.StatusNoContent, "DELETE", "/api/v1/messages/"+q3.ID, nil, nil)
	if n := countOf(st.next(api.EventInboxChanged)); n != 0 {
		t.Fatalf("count after deletion %d", n)
	}

	alice.must(http.StatusNoContent, "PUT", turnPath(a, 2), turnBody(2, te("y", "more FAKE-SECRET")), nil)
	st.next(api.EventInboxChanged)
	alice.must(http.StatusNoContent, "DELETE", turnPath(a, 2), nil, nil)
	if n := countOf(st.next(api.EventInboxChanged)); n != 0 {
		t.Fatalf("count after deleting the held turn %d", n)
	}
}

func TestActivity(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	bob := r.client(t, "dev:bob:acme-devs")
	carol := r.client(t, "dev:carol")
	bRes := bob.registerWorkingOn("b1", "acme/api", "Metrics for rejected requests")
	cRes := carol.registerWorkingOn("c1", "secret/vault", "Vault rotation")
	private := bob.registerWorkingOn("b2", "acme/api", "Private work")
	yes := true
	bob.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+private.Session.ID, api.UpdateSessionRequest{Private: &yes}, nil)

	q := bob.post(api.PostMessageRequest{SessionID: bRes.Session.ID, Scope: new(repoScope("acme/api")), Kind: api.KindQuestion,
		Body: "Is anyone changing the **rate limiter**?\nSecond line"})
	bob.post(api.PostMessageRequest{SessionID: bRes.Session.ID, ThreadID: q.ID, Kind: api.KindAnswer, Body: "no"})
	gone := bob.fixturePost(api.PostMessageRequest{Scope: new(repoScope("acme/api")), Kind: api.KindNote, Body: "deleted soon"})
	bob.must(http.StatusNoContent, "DELETE", "/api/v1/messages/"+gone.ID, nil, nil)
	carol.fixturePost(api.PostMessageRequest{Scope: new(repoScope("secret/vault")), Kind: api.KindNote, Body: "vault secret"})
	// a direct room between dave and bob's session is not alice's
	r.client(t, "dev:dave:acme-devs").fixturePost(api.PostMessageRequest{ToSessionID: bRes.Session.ID, Kind: api.KindNote, Body: "direct to carol"})
	bob.must(http.StatusOK, "POST", "/api/v1/sessions/"+bRes.Session.ID+"/end", nil, nil)
	bob.must(http.StatusOK, "POST", "/api/v1/sessions/"+private.Session.ID+"/end", nil, nil)
	carol.must(http.StatusOK, "POST", "/api/v1/sessions/"+cRes.Session.ID+"/end", nil, nil)

	var act api.Activity
	alice.must(http.StatusOK, "GET", "/api/v1/me/activity", nil, &act)
	var got []string
	for _, it := range act.Items {
		got = append(got, it.Type+":"+it.Excerpt+it.SessionName)
		if strings.Contains(it.Excerpt, "vault") || strings.Contains(it.Excerpt, "carol") || it.SessionName == "Private work" ||
			it.SessionName == "Vault rotation" {
			t.Fatalf("activity shows what alice may not see: %+v", it)
		}
	}
	want := []string{
		"session_ended:Metrics for rejected requests",
		"message:noMetrics for rejected requests",
		"message:Is anyone changing the **rate limiter**?Metrics for rejected requests",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("activity\n%v\nwant\n%v", got, want)
	}
	question := act.Items[2]
	if question.Replies != 1 || question.Kind != api.KindQuestion || question.ID != q.ID || question.About == nil ||
		question.About.Repo != "acme/api" || question.Author.SessionName != "Metrics for rejected requests" {
		t.Fatalf("question item %+v", question)
	}
	if reply := act.Items[1]; reply.ThreadID != q.ID {
		t.Fatalf("reply item %+v", reply)
	}
	alice.must(http.StatusOK, "GET", "/api/v1/me/activity?limit=1", nil, &act)
	if len(act.Items) != 1 {
		t.Fatalf("limited %+v", act)
	}
	alice.must(http.StatusBadRequest, "GET", "/api/v1/me/activity?limit=x", nil, nil)
	// Stopped sessions left out take no place within the limit.
	alice.must(http.StatusOK, "GET", "/api/v1/me/activity?type=message&limit=2", nil, &act)
	if len(act.Items) != 2 || act.Items[0].Type != api.ActivityMessage || act.Items[1].ID != q.ID {
		t.Fatalf("messages only %+v", act)
	}
	alice.must(http.StatusBadRequest, "GET", "/api/v1/me/activity?type=session_ended", nil, nil)
}

func TestSessionNameEverywhere(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	bob := r.client(t, "dev:bob:acme-devs")
	res := alice.registerWorkingOn("a1", "acme/api", "Rate limiter")
	if res.Session.SessionName != "Rate limiter" {
		t.Fatalf("registered %+v", res.Session)
	}
	plain := alice.register("a2", "acme/api", "feat/plain")
	if plain.Session.SessionName != "feat/plain" {
		t.Fatalf("branch fallback %+v", plain.Session)
	}
	// An attribute only its owner sees does not name the session for others.
	var hidden api.RegisterSessionResponse
	alice.must(http.StatusOK, "POST", "/api/v1/sessions", api.RegisterSessionRequest{
		Harness: api.HarnessClaudeCode, HarnessSessionID: "a3", Repo: "acme/api",
		Attributes: []api.Attribute{{Name: "working_on", Value: "Secret plan", Visibility: api.VisibleToOwner}},
	}, &hidden)
	var sess api.Session
	bob.must(http.StatusOK, "GET", "/api/v1/sessions/"+hidden.Session.ID, nil, &sess)
	if sess.SessionName != hidden.Session.ID[:8] {
		t.Fatalf("bob sees the hidden name: %+v", sess)
	}
	alice.must(http.StatusOK, "GET", "/api/v1/sessions/"+hidden.Session.ID, nil, &sess)
	if sess.SessionName != "Secret plan" {
		t.Fatalf("alice's own name: %+v", sess)
	}

	msg := alice.post(api.PostMessageRequest{SessionID: res.Session.ID, Scope: new(repoScope("acme/api")), Kind: api.KindNote, Body: "budget for retries"})
	if msg.Author.SessionName != "Rate limiter" {
		t.Fatalf("posted %+v", msg.Author)
	}
	hiddenMsg := alice.post(api.PostMessageRequest{SessionID: hidden.Session.ID, Scope: new(repoScope("acme/api")), Kind: api.KindNote, Body: "hidden"})
	for _, m := range bob.thread(hiddenMsg.ID, "").Messages {
		if m.Author.SessionName != hidden.Session.ID[:8] {
			t.Fatalf("thread author %+v", m.Author)
		}
	}
	var one api.Message
	bob.must(http.StatusOK, "GET", "/api/v1/messages/"+msg.ID, nil, &one)
	if one.Author.SessionName != "Rate limiter" {
		t.Fatalf("message %+v", one.Author)
	}
	var presence []api.Presence
	bob.must(http.StatusOK, "GET", "/api/v1/presence?repo=acme/api", nil, &presence)
	names := map[string]string{}
	for _, p := range presence {
		names[p.Session.ID] = p.Session.SessionName
	}
	if names[res.Session.ID] != "Rate limiter" || names[hidden.Session.ID] != hidden.Session.ID[:8] {
		t.Fatalf("presence names %v", names)
	}
	var list []api.Session
	bob.must(http.StatusOK, "GET", "/api/v1/sessions?repo=acme/api", nil, &list)
	for _, s := range list {
		if s.ID == res.Session.ID && s.SessionName != "Rate limiter" {
			t.Fatalf("sessions list %+v", s)
		}
	}
	var hits []api.SearchHit
	bob.must(http.StatusOK, "GET", "/api/v1/search?q=retries", nil, &hits)
	if len(hits) != 1 || hits[0].Owner.SessionName != "Rate limiter" {
		t.Fatalf("search hits %+v", hits)
	}

	// The thread root counts its replies.
	alice.fixturePost(api.PostMessageRequest{ThreadID: msg.ID, Kind: api.KindNote, Body: "reply"})
	bob.must(http.StatusOK, "GET", "/api/v1/messages/"+msg.ID, nil, &one)
	if one.Replies != 1 {
		t.Fatalf("replies %+v", one)
	}
}

func TestSessionExchanges(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	a := r.client(t, "dev:alice:acme-devs")
	b := r.client(t, "dev:bob:acme-devs")
	first := a.registerWorkingOn("aa", "acme/api", "first")
	me := a.registerWorkingOn("aa", "acme/api", "changed").Session
	peer := b.registerWorkingOn("bb", "acme/api", "changed").Session
	if me.SessionHandle == "" || me.SessionHandle != first.Session.SessionHandle || me.SessionHandle == peer.SessionHandle || me.SessionName != "changed" {
		t.Fatal(me, peer)
	}
	b.post(api.PostMessageRequest{SessionID: peer.ID, Scope: new(repoScope("acme/api")), Kind: api.KindNote, Body: "history only"})
	q := a.post(api.PostMessageRequest{SessionID: me.ID, ToSessionID: peer.ID, Kind: api.KindQuestion, Body: "ready?"})
	path := "/api/v1/sessions/" + me.ID + "/exchanges"
	b.must(403, "GET", path, nil, nil)
	var out api.Exchanges
	a.must(200, "GET", path, nil, &out)
	if len(out.Items) != 1 || out.Talking != 1 || out.Waiting != 1 || out.Items[0].PeerHandle != peer.SessionHandle || out.Items[0].Author.SessionHandle != me.SessionHandle {
		t.Fatalf("%+v", out)
	}
	b.post(api.PostMessageRequest{SessionID: peer.ID, ToSessionID: me.ID, ThreadID: q.ID, Kind: api.KindAnswer, Body: "yes"})
	a.must(200, "GET", path, nil, &out)
	if len(out.Items) != 2 || out.Waiting != 0 || out.Items[1].Author.SessionHandle != peer.SessionHandle {
		t.Fatalf("%+v", out)
	}
}
