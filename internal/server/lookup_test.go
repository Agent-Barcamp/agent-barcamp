package server

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

func entryAt(key string, at time.Time) api.TranscriptEntry {
	return api.TranscriptEntry{Key: key, At: at, Role: "assistant", Content: key}
}

// Turns are read a page at a time, from a turn or from the turn running at
// a time; quarantined turns stay hidden from others in every page.
func TestTurnPages(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	sess := alice.register("h1", "acme/api", "main").Session
	t0 := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	// turn n runs from t0+10n minutes to t0+10n+5 minutes
	for seq := int64(1); seq <= 3; seq++ {
		start := t0.Add(time.Duration(seq) * 10 * time.Minute)
		alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, seq), turnBody(seq,
			entryAt(fmt.Sprintf("t%d-a", seq), start), entryAt(fmt.Sprintf("t%d-b", seq), start.Add(5*time.Minute))), nil)
	}
	seqs := func(turns []api.Turn) string {
		var out []string
		for _, t := range turns {
			out = append(out, fmt.Sprint(t.TurnSeq))
		}
		return strings.Join(out, ",")
	}
	at := func(d time.Duration) string { return url.QueryEscape(t0.Add(d).Format(time.RFC3339Nano)) }
	bob := r.client(t, "dev:bob:acme-devs")
	var turns []api.Turn
	for _, c := range []struct{ query, want string }{
		{"", "1,2,3"},
		{"limit=2", "1,2"},
		{"from=2", "2,3"},
		{"from=2&limit=1", "2"},
		{"from=9", ""},
		{"at=" + at(22*time.Minute), "2,3"},
		{"limit=1&at=" + at(30*time.Minute), "3"},
		{"limit=1&at=" + at(35*time.Minute), "3"},
		{"at=" + at(27*time.Minute), ""},
		{"at=" + at(-time.Minute), ""},
	} {
		bob.must(http.StatusOK, "GET", turnsPath(sess.ID)+"?"+c.query, nil, fresh(&turns))
		if got := seqs(turns); got != c.want {
			t.Errorf("%q: turns %q, want %q", c.query, got, c.want)
		}
	}
	for _, query := range []string{"limit=0", "from=0", "from=x", "at=yesterday", "from=1&at=" + at(0)} {
		bob.must(http.StatusBadRequest, "GET", turnsPath(sess.ID)+"?"+query, nil, nil)
	}

	if _, err := r.pool.Exec(context.Background(), `UPDATE turns SET scan_state = 'hit' WHERE session_id = $1 AND turn_seq = 1`, sess.ID); err != nil {
		t.Fatal(err)
	}
	bob.must(http.StatusOK, "GET", turnsPath(sess.ID)+"?limit=1", nil, fresh(&turns))
	if got := seqs(turns); got != "2" {
		t.Fatalf("others' first page %q", got)
	}
	bob.must(http.StatusOK, "GET", turnsPath(sess.ID)+"?at="+at(12*time.Minute), nil, fresh(&turns))
	if got := seqs(turns); got != "" {
		t.Fatalf("others found a quarantined turn by time: %q", got)
	}
	alice.must(http.StatusOK, "GET", turnsPath(sess.ID)+"?limit=1", nil, fresh(&turns))
	if got := seqs(turns); got != "1" {
		t.Fatalf("owner's first page %q", got)
	}
}

// A message is read by whoever may read its room; others, and everybody
// after its deletion, get 404.
func TestGetMessage(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	sess := alice.register("h1", "acme/api", "main").Session
	m := alice.post(api.PostMessageRequest{SessionID: sess.ID, Scope: new(repoScope("acme/api")), Kind: api.KindNote, Body: "moved the queue"})

	var got api.Message
	r.client(t, "dev:bob:acme-devs").must(http.StatusOK, "GET", "/api/v1/messages/"+m.ID, nil, &got)
	if got.ID != m.ID || got.Author.SessionID != sess.ID || got.Body != "moved the queue" || !got.CreatedAt.Equal(m.CreatedAt) {
		t.Fatalf("message %+v", got)
	}
	eve := r.client(t, "dev:eve")
	eve.must(http.StatusNotFound, "GET", "/api/v1/messages/"+m.ID, nil, nil)
	eve.must(http.StatusNotFound, "GET", "/api/v1/messages/nope", nil, nil)

	// Direct messages only for their participants.
	carl := r.client(t, "dev:carl:acme-devs").enrol("laptop")
	carlSess := carl.register("h2", "acme/api", "main").Session
	dm := alice.post(api.PostMessageRequest{SessionID: sess.ID, ToSessionID: carlSess.ID, Kind: api.KindNote, Body: "psst"})
	carl.must(http.StatusOK, "GET", "/api/v1/messages/"+dm.ID, nil, &got)
	r.client(t, "dev:bob:acme-devs").must(http.StatusNotFound, "GET", "/api/v1/messages/"+dm.ID, nil, nil)

	alice.must(http.StatusNoContent, "DELETE", "/api/v1/messages/"+m.ID, nil, nil)
	alice.must(http.StatusNotFound, "GET", "/api/v1/messages/"+m.ID, nil, nil)
}

// TestMessageLookup checks that a message comes with what it is about and the
// root of its thread.
func TestMessageLookup(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs")
	q := alice.fixturePost(api.PostMessageRequest{Scope: new(repoScope("acme/api")), Kind: api.KindQuestion, Body: "why?"})
	reply := alice.fixturePost(api.PostMessageRequest{ThreadID: q.ID, Kind: api.KindAnswer, Body: "because"})
	var got api.MessageLookup
	alice.must(http.StatusOK, "GET", "/api/v1/messages/"+reply.ID, nil, &got)
	if got.ID != reply.ID || got.Body != "because" || got.About == nil || got.About.Repo != "acme/api" ||
		got.ThreadRoot == nil || got.ThreadRoot.ID != q.ID || got.ThreadRoot.Body != "why?" {
		t.Fatalf("lookup %+v", got)
	}
	got = api.MessageLookup{}
	alice.must(http.StatusOK, "GET", "/api/v1/messages/"+q.ID, nil, &got)
	if got.ThreadRoot != nil || got.Replies != 1 {
		t.Fatalf("lookup of a root %+v", got)
	}
}
