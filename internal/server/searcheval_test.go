package server

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/searcheval"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

// corpusIDs maps the server's ids of a loaded corpus to its labels.
type corpusIDs struct {
	sessions map[string]string
	messages map[string]string
}

// label names a search hit in the corpus's relevance labels.
func (c corpusIDs) label(h api.SearchHit) string {
	switch h.Type {
	case "turn":
		return searcheval.TurnLabel(c.sessions[h.SessionID], h.TurnSeq)
	case "summary":
		return searcheval.SummaryLabel(c.sessions[h.ID])
	default:
		return searcheval.MessageLabel(c.messages[h.ID])
	}
}

// loadCorpus registers the sessions, uploads their turns, posts their
// messages and stores their summaries.
func loadCorpus(t *testing.T, r *replica, sessions []searcheval.Session) corpusIDs {
	t.Helper()
	ctx := context.Background()
	ids := corpusIDs{sessions: map[string]string{}, messages: map[string]string{}}
	summaries := map[string]string{}
	for _, s := range sessions {
		c := r.client(t, "dev:"+s.Person+":acme-devs")
		res := c.register(s.Label, s.Repo, s.Branch)
		ids.sessions[res.Session.ID] = s.Label
		for _, turn := range s.Turns {
			c.must(http.StatusNoContent, "PUT", turnPath(res.Session.ID, turn.Seq), turnBody(turn.Seq, turn.Entries...), nil)
		}
		for _, m := range s.Messages {
			var room string
			for _, rm := range res.Rooms {
				if rm.Kind == api.RoomRepo {
					room = rm.ID
				}
			}
			msg := c.post(api.PostMessageRequest{SessionID: res.Session.ID, RoomID: room, Kind: m.Kind, Body: m.Body})
			ids.messages[msg.ID] = m.Label
		}
		if s.Summary != "" {
			summaries[res.Session.ID] = s.Summary
			c.must(http.StatusOK, "POST", "/api/v1/sessions/"+res.Session.ID+"/end", nil, nil)
		}
	}
	future := time.Now().Add(time.Hour)
	for {
		sess, ok, err := r.srv.Store.ClaimSummary(ctx, future, future, time.Minute, 3)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		if err := r.srv.Store.FinishSummary(ctx, sess.ID, summaries[sess.ID], "eval"); err != nil {
			t.Fatal(err)
		}
	}
	return ids
}

// TestSearchEvaluation loads the evaluation corpus and reports recall@10,
// nDCG@10 and MRR per query category. It runs only with
// BARCAMP_SEARCH_EVAL=1; -v prints the report and each query's ranking.
func TestSearchEvaluation(t *testing.T) {
	if os.Getenv("BARCAMP_SEARCH_EVAL") == "" {
		t.Skip("BARCAMP_SEARCH_EVAL is not set")
	}
	r := newCluster(t, 1, nil)[0]
	// BARCAMP_SEARCH_EVAL=fts leaves the trigram index out.
	if os.Getenv("BARCAMP_SEARCH_EVAL") != "fts" {
		if ok, err := r.srv.Store.EnableTrigram(context.Background()); err != nil || !ok {
			t.Fatalf("trigram index: %v %v", ok, err)
		}
	}
	ids := loadCorpus(t, r, searcheval.Corpus())
	reader := r.client(t, "dev:eval:acme-devs")
	var report searcheval.Report
	for _, q := range searcheval.Queries() {
		var hits []api.SearchHit
		reader.must(http.StatusOK, "GET", "/api/v1/search?"+url.Values{"q": {q.Q}, "limit": {"10"}}.Encode(), nil, fresh(&hits))
		var ranking []string
		for _, h := range hits {
			ranking = append(ranking, ids.label(h))
		}
		s := searcheval.Score(ranking, q.Relevant)
		report.Add(q.Category, s)
		t.Logf("%-10s R=%.2f nDCG=%.2f RR=%.2f %-55q -> %s", q.Category, s.Recall, s.NDCG, s.MRR, q.Q,
			strings.Join(ranking[:min(len(ranking), 5)], " "))
	}
	t.Logf("\n%s", report.Table())
}

// TestSearchLoad uploads BARCAMP_SEARCH_LOAD generated turns and reports
// the latency of searches over them. It runs only when that variable is
// set.
func TestSearchLoad(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("BARCAMP_SEARCH_LOAD"))
	if n == 0 {
		t.Skip("BARCAMP_SEARCH_LOAD is not set")
	}
	r := newCluster(t, 1, nil)[0]
	ctx := context.Background()
	// BARCAMP_SEARCH_LOAD_FTS=1 leaves the trigram index out.
	if os.Getenv("BARCAMP_SEARCH_LOAD_FTS") == "" {
		if ok, err := r.srv.Store.EnableTrigram(ctx); err != nil || !ok {
			t.Fatalf("trigram index: %v %v", ok, err)
		}
	}
	const turnsPerSession = 40
	sessions := searcheval.Noise(n/turnsPerSession+1, 99)
	start := time.Now()
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		done int
	)
	// Development sign-in creates each person's workstation on first use,
	// which parallel first requests race for.
	signedIn := map[string]bool{}
	for _, s := range sessions {
		if !signedIn[s.Person] {
			signedIn[s.Person] = true
			r.client(t, "dev:"+s.Person+":acme-devs").must(http.StatusOK, "GET", "/api/v1/rooms", nil, nil)
		}
	}
	work := make(chan int)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				s := sessions[i]
				c := r.client(t, "dev:"+s.Person+":acme-devs")
				res := c.register(fmt.Sprintf("load-%d", i), s.Repo, s.Branch)
				for seq := int64(1); seq <= turnsPerSession; seq++ {
					src := sessions[(i+int(seq))%len(sessions)]
					turn := src.Turns[int(seq)%len(src.Turns)]
					if _, _, err := r.srv.Store.UpsertTurn(ctx, store.TurnUpload{SessionID: res.Session.ID, TurnSeq: seq,
						Entries: turn.Entries}, nil); err != nil {
						t.Error(err)
						return
					}
				}
				mu.Lock()
				done += turnsPerSession
				mu.Unlock()
			}
		}()
	}
	for i := 0; i < len(sessions) && i*turnsPerSession < n; i++ {
		work <- i
	}
	close(work)
	wg.Wait()
	t.Logf("uploaded %d turns in %s", done, time.Since(start).Round(time.Second))
	if _, err := r.pool.Exec(ctx, "ANALYZE"); err != nil {
		t.Fatal(err)
	}
	reader := r.client(t, "dev:eval:acme-devs")
	queries := []string{"error", "upload times out", "context deadline exceeded", "CrashLoopBackOff",
		"invoice payment", "TestUploadInvoice", "request_id", `"leaks memory"`, "cluster pod restarts", "schema migration fails"}
	var lat []time.Duration
	for round := range 10 {
		for _, q := range queries {
			t0 := time.Now()
			var hits []api.SearchHit
			reader.must(http.StatusOK, "GET", "/api/v1/search?"+url.Values{"q": {q}, "limit": {"10"}}.Encode(), nil, fresh(&hits))
			lat = append(lat, time.Since(t0))
			if round == 0 {
				t.Logf("%-30q %d hits in %s", q, len(hits), lat[len(lat)-1].Round(time.Millisecond))
			}
		}
	}
	slices.Sort(lat)
	t.Logf("%d searches: p50 %s, p95 %s, max %s", len(lat), lat[len(lat)/2].Round(time.Millisecond),
		lat[len(lat)*95/100].Round(time.Millisecond), lat[len(lat)-1].Round(time.Millisecond))
	var rows []string
	for _, table := range []string{"turns", "turn_chunks"} {
		var size string
		if err := r.pool.QueryRow(ctx, `SELECT COALESCE(pg_size_pretty(sum(pg_total_relation_size(c.oid))), 'none') || ' in ' || count(*) || ' partitions' FROM pg_inherits i
			JOIN pg_class c ON c.oid = i.inhrelid JOIN pg_class p ON p.oid = i.inhparent WHERE p.relname = $1
			AND p.relnamespace = to_regnamespace(current_schema())::oid`, table).Scan(&size); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, table+" "+size)
	}
	var chunks int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM turn_chunks`).Scan(&chunks); err != nil {
		t.Fatal(err)
	}
	t.Logf("sizes: %s; %d chunks", strings.Join(rows, ", "), chunks)
}
