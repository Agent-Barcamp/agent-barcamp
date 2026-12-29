package server

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// mine returns the repositories and tickets that are a person's.
func mine(t *testing.T, r *replica, person string) []string {
	t.Helper()
	ctx := context.Background()
	joined, err := r.srv.Store.JoinedRooms(ctx, person, time.Now().Add(-api.JoinedWindow))
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for id := range joined {
		room, err := r.srv.Store.GetRoom(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(room.Kind)+" "+room.Key)
	}
	slices.Sort(out)
	return out
}

// TestMineWithoutMemberships checks that a person whose sessions join
// nothing has the repositories they worked in and the tickets they held or
// posted about.
func TestMineWithoutMemberships(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/web")
	// written first, so that the tickets are linked to acme/web only
	for _, key := range []string{"PROJ-1", "PROJ-2", "PROJ-3"} {
		bob.write(api.PostMessageRequest{Kind: api.KindNote, Body: "about " + key, Scope: new(ticketScope(key))})
	}
	inRepo := bob.write(api.PostMessageRequest{Kind: api.KindNote, Body: "in api", Scope: new(repoScope("acme/api"))})
	want(t, "only the repository", mine(t, r, "alice"), "repo acme/api")

	alice.show(r, ticketScope("PROJ-1"))
	alice.show(r) // given up
	alice.write(api.PostMessageRequest{Kind: api.KindNote, Body: "mine too", Scope: new(ticketScope("PROJ-2"))})
	want(t, "held and posted about", mine(t, r, "alice"), "repo acme/api", "task PROJ-1", "task PROJ-2")

	alice.must(http.StatusOK, "POST", "/api/v1/sessions/"+alice.id+"/end", nil, nil)
	want(t, "ended lately", mine(t, r, "alice"), "repo acme/api", "task PROJ-1", "task PROJ-2")
	var feed api.Activity
	alice.must(http.StatusOK, "GET", "/api/v1/me/activity?scope=joined&limit=100", nil, &feed)
	var sawMessage, sawEnded bool
	for _, item := range feed.Items {
		sawMessage = sawMessage || item.ID == inRepo.ID
		sawEnded = sawEnded || item.Type == api.ActivitySessionEnded && item.SessionID == alice.id
	}
	if !sawMessage || !sawEnded {
		t.Errorf("activity %+v", feed.Items)
	}

	if _, err := r.pool.Exec(context.Background(), `UPDATE sessions SET ended_at = now() - interval '15 days' WHERE id = $1`, alice.id); err != nil {
		t.Fatal(err)
	}
	want(t, "ended long ago", mine(t, r, "alice"))
}

func TestLookupNamesBothEndsOfADirectConversation(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	bob := startActor(t, r, "dev:bob:acme-devs", "acme/api")
	m := alice.write(api.PostMessageRequest{Kind: api.KindNote, Body: "hi", ToSessionID: bob.id})
	for _, who := range []actor{alice, bob} {
		var got api.MessageLookup
		who.must(http.StatusOK, "GET", "/api/v1/messages/"+m.ID, nil, &got)
		ends := []string{}
		for _, p := range got.Between {
			if p.SessionHandle == "" {
				t.Errorf("end without a handle: %+v", p)
			}
			ends = append(ends, p.Person+" "+p.SessionID)
		}
		slices.Sort(ends)
		want(t, "between", ends, "alice "+alice.id, "bob "+bob.id)
	}
	n := alice.write(api.PostMessageRequest{Kind: api.KindNote, Body: "all", Scope: new(repoScope("acme/api"))})
	var got api.MessageLookup
	alice.must(http.StatusOK, "GET", "/api/v1/messages/"+n.ID, nil, &got)
	if got.Between != nil {
		t.Errorf("between of a repository note: %+v", got.Between)
	}
}

func TestThreadPageFullByCountSaysSo(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := startActor(t, r, "dev:alice:acme-devs", "acme/api")
	root := alice.write(api.PostMessageRequest{Kind: api.KindNote, Body: "one", Scope: new(repoScope("acme/api"))})
	second := alice.write(api.PostMessageRequest{Kind: api.KindNote, Body: "two", ThreadID: root.ID})
	alice.write(api.PostMessageRequest{Kind: api.KindNote, Body: "three", ThreadID: root.ID})
	page := func(query string) api.MessagePage {
		var p api.MessagePage
		alice.must(http.StatusOK, "GET", "/api/v1/messages/"+root.ID+"/thread?"+query, nil, &p)
		return p
	}
	if p := page("limit=2"); len(p.Messages) != 2 || !p.Truncated || p.NextBefore != second.Seq {
		t.Errorf("first page %+v", p)
	}
	for _, query := range []string{"limit=3", "limit=2&before=" + strconv.FormatInt(second.Seq, 10)} {
		if p := page(query); p.Truncated || p.NextBefore != 0 {
			t.Errorf("%s: %+v", query, p)
		}
	}
}

func TestRetentionNamesWhatIsKept(t *testing.T) {
	cfg := testConfig()
	for _, row := range cfg.retentionOverview() {
		if strings.Contains(strings.ToLower(row.Item+" "+row.Kept), "room") {
			t.Errorf("%q kept %q", row.Item, row.Kept)
		}
	}
}

// TestJoinedScope checks that the activity feed of scope joined holds only
// what is the caller's: where their sessions are or were during the last 14
// days, and what they posted about.
func TestJoinedScope(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	bob := r.client(t, "dev:bob:acme-devs")
	alice.registerWorkingOn("a1", "acme/api", "x")
	recent := alice.registerWorkingOn("a2", "acme/recent", "y").Session.ID
	old := alice.registerWorkingOn("a3", "acme/old", "z").Session.ID
	web := bob.registerWorkingOn("b1", "acme/web", "w").Session.ID
	for repo, body := range map[string]string{"acme/recent": "recent news", "acme/old": "old news", "acme/web": "web news"} {
		bob.fixturePost(api.PostMessageRequest{Scope: new(repoScope(repo)), Kind: api.KindNote, Body: body})
	}
	bob.fixturePost(api.PostMessageRequest{Scope: new(repoScope("acme/api")), Kind: api.KindWarning, Body: "api news"})
	for id, ago := range map[string]string{recent: "13 days", old: "15 days"} {
		if _, err := r.pool.Exec(context.Background(), `UPDATE sessions SET state = 'ended', ended_at = now() - $2::interval
			WHERE id = $1`, id, ago); err != nil {
			t.Fatal(err)
		}
	}

	excerpts := func(path string) []string {
		var act api.Activity
		alice.must(http.StatusOK, "GET", path, nil, &act)
		var out []string
		for _, it := range act.Items {
			if it.Type == api.ActivityMessage {
				out = append(out, it.Excerpt)
			}
		}
		slices.Sort(out)
		return out
	}
	want(t, "joined", excerpts("/api/v1/me/activity?scope=joined"), "api news", "recent news")
	want(t, "all", excerpts("/api/v1/me/activity?scope=all"), "api news", "old news", "recent news", "web news")
	want(t, "without scope", excerpts("/api/v1/me/activity"), "api news", "old news", "recent news", "web news")
	alice.must(http.StatusBadRequest, "GET", "/api/v1/me/activity?scope=mine", nil, nil)
	// a session that ended where the caller has nothing to do stays out of
	// the joined feed
	bob.must(http.StatusOK, "POST", "/api/v1/sessions/"+web+"/end", nil, nil)
	ended := func(scope string) bool {
		var act api.Activity
		alice.must(http.StatusOK, "GET", "/api/v1/me/activity?scope="+scope, nil, &act)
		return slices.ContainsFunc(act.Items, func(it api.ActivityItem) bool {
			return it.Type == api.ActivitySessionEnded && it.Author.Person == "bob"
		})
	}
	if ended("joined") || !ended("all") {
		t.Fatalf("bob's ended session: joined %v, all %v", ended("joined"), ended("all"))
	}
}
