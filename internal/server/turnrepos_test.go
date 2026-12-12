package server

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// repoTurn is a turn upload that names the repositories the turn touched.
func repoTurn(seq int64, repos []string, entries ...api.TranscriptEntry) api.UploadTurnRequest {
	return api.UploadTurnRequest{TurnSeq: seq, Entries: entries, Repos: repos}
}

func turnSeqs(turns []api.Turn) []int64 {
	out := []int64{}
	for _, t := range turns {
		out = append(out, t.TurnSeq)
	}
	return out
}

func hitSeqs(hits []api.SearchHit) []int64 {
	out := []int64{}
	for _, h := range hits {
		out = append(out, h.TurnSeq)
	}
	slices.Sort(out)
	return out
}

// TestTurnReposDecideAccess checks that a turn is filed under the
// repositories it touched, not under the session's starting repository: a
// session started in acme/api that works in secret/vault shows that work
// only to readers of secret/vault, and a turn that touched both only to
// readers of both.
func TestTurnReposDecideAccess(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	sess := alice.register("h1", "acme/api", "main").Session
	alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, 1),
		repoTurn(1, []string{"acme/api"}, te("a", "tuned the zebra cache")), nil)
	alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, 2),
		repoTurn(2, []string{"secret/vault"}, te("a", "rotated the zebra keys")), nil)
	alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, 3),
		repoTurn(3, []string{"acme/api", "secret/vault"}, te("a", "wired the zebra keys into the cache")), nil)

	bob := r.client(t, "dev:bob:acme-devs")
	carol := r.client(t, "dev:carol")
	erin := r.client(t, "dev:erin:acme-devs")
	ops := r.client(t, "dev:olga:ops")
	for _, c := range []struct {
		name   string
		client *client
		want   []int64
	}{
		{"alice", alice, []int64{1, 2, 3}},
		{"bob", bob, []int64{1}},
		{"carol", carol, []int64{2}},
		{"erin", erin, []int64{1, 2, 3}},
	} {
		var turns []api.Turn
		c.client.must(http.StatusOK, "GET", turnsPath(sess.ID), nil, fresh(&turns))
		if got := turnSeqs(turns); !slices.Equal(got, c.want) {
			t.Errorf("%s reads turns %v, want %v", c.name, got, c.want)
		}
		// a word of each turn, as search shows at most two turns of a session
		found := []int64{}
		for seq, word := range []string{1: "tuned", 2: "rotated", 3: "wired"} {
			var hits []api.SearchHit
			if word != "" {
				c.client.must(http.StatusOK, "GET", "/api/v1/search?q="+word, nil, fresh(&hits))
			}
			if len(hits) == 1 && hits[0].TurnSeq == int64(seq) {
				found = append(found, int64(seq))
			}
		}
		if !slices.Equal(found, c.want) {
			t.Errorf("%s finds turns %v, want %v", c.name, found, c.want)
		}
	}
	var turns []api.Turn
	erin.must(http.StatusOK, "GET", turnsPath(sess.ID), nil, fresh(&turns))
	if len(turns) == 3 && !slices.Equal(turns[2].Repos, []string{"acme/api", "secret/vault"}) {
		t.Errorf("turn repos %v", turns[2].Repos)
	}
	// Carol sees the session, which worked in secret/vault. The operators
	// group reads no turn that touched a repository.
	carol.must(http.StatusOK, "GET", "/api/v1/sessions/"+sess.ID, nil, nil)
	ops.must(http.StatusOK, "GET", turnsPath(sess.ID), nil, fresh(&turns))
	if len(turns) != 0 {
		t.Errorf("operators read %v", turnSeqs(turns))
	}
	var got api.Session
	alice.must(http.StatusOK, "GET", "/api/v1/sessions/"+sess.ID, nil, &got)
	if !slices.Equal(got.Repos, []string{"acme/api", "secret/vault"}) {
		t.Errorf("session repos %v", got.Repos)
	}

	// Repository filters match the repositories of the turn; the session
	// shows one of its matching turns and counts the others.
	for _, c := range []struct {
		repo string
		want []int64
	}{
		{"secret/vault", []int64{2, 3}},
		{"acme/api", []int64{1, 3}},
	} {
		var hits []api.SearchHit
		erin.must(http.StatusOK, "GET", "/api/v1/search?q=zebra&repo="+url.QueryEscape(c.repo), nil, fresh(&hits))
		if len(hits) != 1 || !slices.Contains(c.want, hits[0].TurnSeq) || 1+hits[0].MoreInSession != len(c.want) {
			t.Errorf("repo=%s finds %v (%+v), want %v", c.repo, hitSeqs(hits), hits, c.want)
		}
	}
	var listed []api.Session
	carol.must(http.StatusOK, "GET", "/api/v1/sessions?repo=secret/vault", nil, fresh(&listed))
	if len(listed) != 1 || listed[0].ID != sess.ID {
		t.Errorf("carol lists %+v", listed)
	}
}

// TestSessionWithoutRepoLaterTouchingOne checks that a session started
// outside any repository keeps its repository-less turns to its owner and
// the operators group, while a later turn in a repository reaches that
// repository's readers, and that the session's current repository follows
// the helper.
func TestSessionWithoutRepoLaterTouchingOne(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	sess := alice.register("h1", "", "").Session
	alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, 1),
		repoTurn(1, []string{}, te("a", "scratch notes about the giraffe")), nil)

	bob := r.client(t, "dev:bob:acme-devs")
	ops := r.client(t, "dev:olga:ops")
	bob.must(http.StatusNotFound, "GET", turnsPath(sess.ID), nil, nil)

	alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, 2),
		repoTurn(2, []string{"acme/api"}, te("a", "fixed the giraffe endpoint")), nil)
	repo := "acme/api"
	var updated api.Session
	alice.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+sess.ID, api.UpdateSessionRequest{
		Repo: &repo, AutoJoin: []api.RoomRef{{Kind: api.RoomRepo, Key: repo}},
	}, &updated)
	if updated.Repo != "acme/api" {
		t.Fatalf("current repository %q", updated.Repo)
	}

	var turns []api.Turn
	bob.must(http.StatusOK, "GET", turnsPath(sess.ID), nil, fresh(&turns))
	if got := turnSeqs(turns); !slices.Equal(got, []int64{2}) {
		t.Errorf("bob reads %v", got)
	}
	ops.must(http.StatusOK, "GET", turnsPath(sess.ID), nil, fresh(&turns))
	if got := turnSeqs(turns); !slices.Equal(got, []int64{1}) {
		t.Errorf("operators read %v", got)
	}
	var hits []api.SearchHit
	bob.must(http.StatusOK, "GET", "/api/v1/search?q=giraffe", nil, fresh(&hits))
	if got := hitSeqs(hits); !slices.Equal(got, []int64{2}) {
		t.Errorf("bob finds %v", got)
	}
	var listed []api.Session
	bob.must(http.StatusOK, "GET", "/api/v1/sessions?repo=acme/api", nil, fresh(&listed))
	if len(listed) != 1 || listed[0].ID != sess.ID {
		t.Errorf("bob lists %+v", listed)
	}
	rooms, err := r.srv.Store.SessionRooms(context.Background(), sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	joined := false
	for _, room := range rooms {
		joined = joined || (room.Kind == api.RoomRepo && room.Key == "acme/api")
	}
	if !joined {
		t.Errorf("session rooms %+v", rooms)
	}
}

// TestTurnWithoutReposKeepsTheSessionRepo checks the upload of a client
// that does not track repositories per turn: its turns get the session's
// repository.
func TestTurnWithoutReposKeepsTheSessionRepo(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	sess := alice.register("h1", "acme/api", "main").Session
	alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, 1), turnBody(1, te("a", "legacy upload")), nil)
	var turns []api.Turn
	r.client(t, "dev:bob:acme-devs").must(http.StatusOK, "GET", turnsPath(sess.ID), nil, fresh(&turns))
	if len(turns) != 1 || !slices.Equal(turns[0].Repos, []string{"acme/api"}) {
		t.Fatalf("turns %+v", turns)
	}
	alice.must(http.StatusBadRequest, "PUT", turnPath(sess.ID, 2), repoTurn(2, []string{" "}, te("b", "x")), nil)
}

// TestSummaryNeedsEveryTurn checks that a session's summary, made from all
// its turns, is readable only by those who may read every one of them.
func TestSummaryNeedsEveryTurn(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	ctx := context.Background()
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	sess := alice.register("h1", "acme/api", "main").Session
	alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, 1), repoTurn(1, []string{"acme/api"}, te("a", "one")), nil)
	alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, 2), repoTurn(2, []string{"secret/vault"}, te("a", "two")), nil)
	alice.must(http.StatusOK, "POST", "/api/v1/sessions/"+sess.ID+"/end", nil, nil)
	if claimed, ok, err := r.srv.Store.ClaimSummary(ctx, time.Now().Add(time.Minute), time.Now(), time.Minute, 3); err != nil || !ok || claimed.ID != sess.ID {
		t.Fatalf("claim %v %v", ok, err)
	}
	if err := r.srv.Store.FinishSummary(ctx, sess.ID, "worked on the okapi", "small"); err != nil {
		t.Fatal(err)
	}
	r.client(t, "dev:bob:acme-devs").must(http.StatusNotFound, "GET", "/api/v1/sessions/"+sess.ID+"/summary", nil, nil)
	r.client(t, "dev:carol").must(http.StatusNotFound, "GET", "/api/v1/sessions/"+sess.ID+"/summary", nil, nil)
	r.client(t, "dev:erin:acme-devs").must(http.StatusOK, "GET", "/api/v1/sessions/"+sess.ID+"/summary", nil, nil)
	var hits []api.SearchHit
	r.client(t, "dev:bob:acme-devs").must(http.StatusOK, "GET", "/api/v1/search?q=okapi", nil, fresh(&hits))
	if len(hits) != 0 {
		t.Errorf("bob finds the summary: %+v", hits)
	}
	r.client(t, "dev:erin:acme-devs").must(http.StatusOK, "GET", "/api/v1/search?q=okapi", nil, fresh(&hits))
	if len(hits) != 1 || hits[0].Type != "summary" || !slices.Equal(hits[0].Repos, []string{"acme/api", "secret/vault"}) {
		t.Errorf("erin's summary hits %+v", hits)
	}
}
