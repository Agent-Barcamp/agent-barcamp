package server

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// mine returns the keys of the rooms that are the caller's.
func mine(c *client) []string {
	c.t.Helper()
	var rooms []api.Room
	c.must(http.StatusOK, "GET", "/api/v1/rooms?scope=joined", nil, &rooms)
	out := []string{}
	for _, room := range rooms {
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
	alice := unjoined(t, r, "dev:alice:acme-devs", "acme/api")
	bob := unjoined(t, r, "dev:bob:acme-devs", "acme/web")
	// written first, so that the tickets are linked to acme/web only
	for _, key := range []string{"PROJ-1", "PROJ-2", "PROJ-3"} {
		bob.write(api.PostMessageRequest{Kind: api.KindNote, Body: "about " + key, Scope: new(ticketScope(key))})
	}
	inRepo := bob.write(api.PostMessageRequest{Kind: api.KindNote, Body: "in api", Scope: new(repoScope("acme/api"))})
	want(t, "only the repository", mine(alice.client), "repo acme/api")

	alice.show(r, ticketScope("PROJ-1"))
	alice.show(r) // given up
	alice.write(api.PostMessageRequest{Kind: api.KindNote, Body: "mine too", Scope: new(ticketScope("PROJ-2"))})
	want(t, "held and posted about", mine(alice.client), "repo acme/api", "task PROJ-1", "task PROJ-2")

	alice.must(http.StatusOK, "POST", "/api/v1/sessions/"+alice.id+"/end", nil, nil)
	want(t, "ended lately", mine(alice.client), "repo acme/api", "task PROJ-1", "task PROJ-2")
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
	want(t, "ended long ago", mine(alice.client))
}

func TestLookupNamesBothEndsOfADirectConversation(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := unjoined(t, r, "dev:alice:acme-devs", "acme/api")
	bob := unjoined(t, r, "dev:bob:acme-devs", "acme/api")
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
	alice := unjoined(t, r, "dev:alice:acme-devs", "acme/api")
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
