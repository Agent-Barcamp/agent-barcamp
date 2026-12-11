package server

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

func searchPath(q string, extra ...string) string {
	v := url.Values{"q": {q}}
	for i := 0; i+1 < len(extra); i += 2 {
		v.Set(extra[i], extra[i+1])
	}
	return "/api/v1/search?" + v.Encode()
}

// TestSearchDiversifiesSessions checks that many near-identical turns of
// one session do not bury other items: a session shows at most two turn
// hits, the last one counting the session's other matching turns, and
// search hits name the thread of a reply and the state of their session.
func TestSearchDiversifiesSessions(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	carol := r.client(t, "dev:carol:acme-devs").enrol("desk")
	sess := carol.register("c1", "acme/api", "rename").Session
	for i := int64(1); i <= 6; i++ {
		carol.must(http.StatusNoContent, "PUT", turnPath(sess.ID, i), turnBody(i,
			te("a", "rename GetUserProfile to FetchUserProfile in handler "+strings.Repeat("FetchUserProfile ", 5))), nil)
	}
	room := roomOf(t, carol.register("c2", "acme/api", "main"), api.RoomRepo).ID
	q := carol.post(api.PostMessageRequest{RoomID: room, Kind: api.KindQuestion, Body: "who renamed it?"})
	warning := carol.post(api.PostMessageRequest{RoomID: room, ThreadID: q.ID, Kind: api.KindWarning,
		Body: "FetchUserProfile replaces GetUserProfile; the deprecated alias goes next week"})

	bob := r.client(t, "dev:bob:acme-devs")
	var hits []api.SearchHit
	bob.must(http.StatusOK, "GET", searchPath("FetchUserProfile", "limit", "10"), nil, fresh(&hits))
	turns, more, found := 0, 0, -1
	for i, h := range hits {
		if h.SessionID == sess.ID && h.Type == "turn" {
			turns++
			more += h.MoreInSession
			if h.SessionState != api.StateIdle {
				t.Errorf("hit without session state: %+v", h)
			}
		}
		if h.ID == warning.ID {
			found = i
			if h.ThreadID != q.ID {
				t.Errorf("reply hit thread %q, want %q", h.ThreadID, q.ID)
			}
		}
	}
	if turns != 2 || more != 4 || found < 0 || found > 2 {
		t.Fatalf("turn hits %d (more %d), warning at %d: %+v", turns, more, found, hits)
	}
}

// TestSearchRelaxesAndCollapses checks that a query whose words no item
// holds together falls back to items holding some, marked partial, after
// those holding all; that a turn shows once however many chunks match; and
// that the fallback keeps unreadable items out.
func TestSearchRelaxesAndCollapses(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	sess := alice.register("h1", "acme/api", "main").Session
	carol := r.client(t, "dev:carol").enrol("laptop")
	secret := carol.register("h2", "secret/vault", "main").Session
	long := strings.Repeat("unrelated filler text\n", 600)
	alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, 1), turnBody(1,
		te("a", "rotate the ingress certificate\n"+long+"the ingress certificate again")), nil)
	alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, 2), turnBody(2, te("a", "renew the certificate with the issuer")), nil)
	carol.must(http.StatusNoContent, "PUT", turnPath(secret.ID, 1), turnBody(1, te("a", "vault certificate issuer")), nil)

	bob := r.client(t, "dev:bob:acme-devs")
	var hits []api.SearchHit
	bob.must(http.StatusOK, "GET", searchPath("ingress certificate"), nil, fresh(&hits))
	// turn 1 matches in two chunks but shows once; turn 2 fills the page
	// with one of the two words
	if len(hits) != 2 || hits[0].TurnSeq != 1 || hits[0].Chunk == "" || hits[0].Partial ||
		hits[1].TurnSeq != 2 || !hits[1].Partial {
		t.Fatalf("hits %+v", hits)
	}
	// no item holds all three words; two of them suffice
	bob.must(http.StatusOK, "GET", searchPath("certificate issuer vault"), nil, fresh(&hits))
	if len(hits) != 1 || hits[0].TurnSeq != 2 || !hits[0].Partial {
		t.Fatalf("relaxed hits %+v", hits)
	}
	bob.must(http.StatusOK, "GET", searchPath("certificate issuer"), nil, fresh(&hits))
	if len(hits) != 2 || hits[0].TurnSeq != 2 || hits[0].Partial || !hits[1].Partial {
		t.Fatalf("hits matching all words first %+v", hits)
	}
	var e api.Error
	if code := bob.do("GET", searchPath("-certificate"), nil, &e); code != http.StatusBadRequest {
		t.Fatalf("only exclusions: %d", code)
	}
}

// TestSearchLog checks that searches are logged with their hits, that
// reading a hit afterwards records its rank, that searches of a private
// session are not logged, and that purges delete the log.
func TestSearchLog(t *testing.T) {
	r := newCluster(t, 1, nil)[0]
	ctx := context.Background()
	alice := r.client(t, "dev:alice:acme-devs").enrol("laptop")
	sess := alice.register("h1", "acme/api", "main").Session
	alice.must(http.StatusNoContent, "PUT", turnPath(sess.ID, 1), turnBody(1, te("a", "the broker moved")), nil)
	bob := r.client(t, "dev:bob:acme-devs").enrol("laptop")
	bobSess := bob.register("h2", "acme/web", "main").Session

	var hits []api.SearchHit
	bob.must(http.StatusOK, "GET", searchPath("broker", "session", bobSess.ID), nil, fresh(&hits))
	if len(hits) != 1 {
		t.Fatalf("hits %+v", hits)
	}
	bob.must(http.StatusOK, "GET", turnsPath(sess.ID)+"?chunk="+url.QueryEscape(hits[0].Chunk), nil, nil)
	type logged struct {
		query, session string
		keys           []string
		opened         int
	}
	read := func() []logged {
		rows, err := r.pool.Query(ctx, `SELECT l.query, COALESCE(l.session_id::text, ''), l.hit_keys,
				(SELECT COALESCE(max(o.rank), 0) FROM search_opens o WHERE o.search_id = l.id)
			FROM search_log l WHERE l.person = 'bob' ORDER BY l.id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []logged
		for rows.Next() {
			var l logged
			if err := rows.Scan(&l.query, &l.session, &l.keys, &l.opened); err != nil {
				t.Fatal(err)
			}
			out = append(out, l)
		}
		return out
	}
	got := read()
	if len(got) != 1 || got[0].query != "broker" || got[0].session != bobSess.ID || len(got[0].keys) != 1 ||
		got[0].keys[0] != hits[0].Chunk || got[0].opened != 1 {
		t.Fatalf("log %+v", got)
	}

	private := true
	bob.must(http.StatusOK, "PATCH", "/api/v1/sessions/"+bobSess.ID, api.UpdateSessionRequest{Private: &private}, nil)
	bob.must(http.StatusOK, "GET", searchPath("broker", "session", bobSess.ID), nil, fresh(&hits))
	// another person's session does not make a search private
	alice.must(http.StatusOK, "GET", searchPath("broker", "session", bobSess.ID), nil, fresh(&hits))
	if got := read(); len(got) != 1 {
		t.Fatalf("private search logged: %+v", got)
	}

	bob.must(http.StatusOK, "POST", "/api/v1/me/purge", api.PurgeRequest{Person: "bob"}, nil)
	if got := read(); len(got) != 0 {
		t.Fatalf("log after purge: %+v", got)
	}
}
