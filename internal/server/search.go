package server

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
	"github.com/Agent-Barcamp/agent-barcamp/internal/textsearch"
)

// Timing of search bookkeeping.
const (
	// openWindow is how long after a search reading one of its hits counts
	// as opening it.
	openWindow = time.Hour
	// indexPoll is how often the index job looks for items written before
	// chunked search, such as by replicas of an older version.
	indexPoll = 5 * time.Minute
	// indexBatch is how many items one run of the index job indexes
	// before it checks for cancellation.
	indexBatch = 100
)

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	start := time.Now()
	q := r.URL.Query()
	text := strings.TrimSpace(q.Get("q"))
	if text == "" || len(text) > 500 {
		writeError(w, http.StatusBadRequest, "bad_request", "q must be non-empty and at most 500 characters")
		return
	}
	parsed := textsearch.Parse(text)
	if parsed.Positive() == 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "q needs at least one word or phrase that is not excluded")
		return
	}
	query := store.SearchQuery{
		TSQuery: parsed.TSQuery(false), Fragments: parsed.Fragments(), Repo: strings.Trim(q.Get("repo"), "/"),
		Person: q.Get("person"), Harness: q.Get("harness"), Room: q.Get("room"),
	}
	if query.Room != "" && !validID(query.Room) {
		writeError(w, http.StatusBadRequest, "bad_request", "room must be a room id")
		return
	}
	var ok bool
	if query.Attributes, ok = attributeParams(w, r); !ok {
		return
	}
	if query.Since, ok = queryTime(w, r, "since"); !ok {
		return
	}
	if query.Until, ok = queryTime(w, r, "until"); !ok {
		return
	}
	limit, ok := queryLimit(w, r, 20, 100)
	if !ok {
		return
	}
	ctx := r.Context()
	run := &searchRun{s: s, rd: s.reader(ctx, id), id: id, seen: map[string]bool{}, rooms: map[string]bool{},
		sessions: map[string]bool{}, read: map[string]string{}, shown: map[string]int{}, lastTurn: map[string]int{}}
	query.Own = run.rd.id.Owners()
	hits, err := run.collect(query, limit, false)
	relaxed := false
	if err == nil && len(hits) < limit && parsed.Relaxable() {
		// Too few items match every word: add those that match some.
		query.TSQuery, query.Clauses = parsed.TSQuery(true), parsed.Clauses()
		query.After, query.SkipRepos = nil, run.rd.unreadable()
		_, err = run.collect(query, limit-len(hits), true)
		relaxed = len(run.hits) > len(hits)
		hits = run.hits
	}
	if err == nil {
		err = s.Store.Snippets(ctx, parsed, hits)
	}
	if err == nil {
		err = s.labelHits(ctx, hits)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !s.logAccess(w, r, id, "search", run.read) {
		return
	}
	elapsed := time.Since(start)
	s.Metrics.searchDuration.WithLabelValues(strconv.FormatBool(relaxed)).Observe(elapsed.Seconds())
	s.logSearch(ctx, id, q, text, relaxed, hits, elapsed)
	writeJSON(w, http.StatusOK, hits)
}

// searchRun is the state of one search across its pages of candidates.
type searchRun struct {
	s  *Server
	rd *reader
	id auth.Identity
	// seen holds the keys of candidates already returned, and of the
	// turns that have a hit: a turn shows only its best chunk.
	seen            map[string]bool
	rooms, sessions map[string]bool
	// read maps the sessions whose transcripts the hits show to owners.
	read map[string]string
	// shown counts the turn hits per session, and lastTurn is the index of
	// a session's last turn hit, which counts those left out.
	shown, lastTurn map[string]int
	hits            []api.SearchHit
}

// turnsPerSession is how many turn hits of one session a search shows;
// the last of them counts the session's other matching turns.
const turnsPerSession = 2

// collect pages through candidates until it has limit readable hits or
// has scanned the server's scan limit. Later pages skip the repositories
// found unreadable, so that one busy repository cannot use up the limit.
func (run *searchRun) collect(query store.SearchQuery, limit int, partial bool) ([]api.SearchHit, error) {
	start := len(run.hits)
	for scanned := 0; scanned < run.s.searchScan && len(run.hits)-start < limit; {
		cands, err := run.s.Store.SearchCandidates(run.rd.ctx, query, run.s.searchPage)
		if err == nil {
			err = run.rd.prefetch(candidateRepos(cands))
		}
		if err != nil {
			return nil, err
		}
		scanned += len(cands)
		for _, c := range cands {
			turn := fmt.Sprintf("turn/%s/%d", c.SessionID, c.TurnSeq)
			if run.seen[c.Key] || c.Type == "turn" && run.seen[turn] {
				continue
			}
			allowed, err := run.s.mayReadHit(run.rd, c, run.rooms, run.sessions)
			if err != nil {
				return nil, err
			}
			if !allowed {
				continue
			}
			run.seen[c.Key], run.seen[turn] = true, c.Type == "turn"
			if c.Type == "turn" && run.shown[c.SessionID] >= turnsPerSession {
				// near-identical turns of one session must not bury the rest
				run.hits[run.lastTurn[c.SessionID]].MoreInSession++
				continue
			}
			c.PeerContent = c.Owner.Person != run.id.Person
			c.Partial = partial
			if c.Type != "message" && !run.id.Owns(c.Owner.Person) {
				run.read[c.SessionID] = c.Owner.Person
			}
			if c.Type == "turn" {
				run.shown[c.SessionID]++
				run.lastTurn[c.SessionID] = len(run.hits)
			}
			run.hits = append(run.hits, c.SearchHit)
			if len(run.hits)-start == limit {
				break
			}
		}
		if len(cands) < run.s.searchPage {
			break
		}
		query.After, query.SkipRepos = &cands[len(cands)-1], run.rd.unreadable()
	}
	return run.hits[start:], nil
}

// candidateRepos lists the repositories whose permission decides search
// candidates: those of repo rooms for messages, of sessions for the rest.
func candidateRepos(cands []store.SearchCandidate) []string {
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		switch {
		case c.Type != "message":
			out = append(out, c.Repo)
		case c.Room.Kind == api.RoomRepo:
			out = append(out, c.Room.Key)
		}
	}
	return out
}

// mayReadHit applies the permission rule to a search candidate, caching
// the answers per room and session.
func (s *Server) mayReadHit(rd *reader, c store.SearchCandidate, rooms, sessions map[string]bool) (bool, error) {
	if c.Type == "message" {
		if ok, cached := rooms[c.RoomID]; cached {
			return ok, nil
		}
		ok, err := rd.room(c.Room)
		rooms[c.RoomID] = ok
		return ok, err
	}
	if ok, cached := sessions[c.SessionID]; cached {
		return ok, nil
	}
	ok, err := rd.transcript(store.Session{Session: api.Session{ID: c.SessionID, Owner: c.Owner, Repo: c.Repo}})
	sessions[c.SessionID] = ok
	return ok, err
}

// logSearch records a search for the evaluation of search: the caller's
// own query and the keys of the hits, never their content. A search from
// a private session, named by the session parameter, is not recorded; a
// session that is not the caller's is ignored. Failures are only logged.
func (s *Server) logSearch(ctx context.Context, id auth.Identity, q map[string][]string, text string, relaxed bool,
	hits []api.SearchHit, elapsed time.Duration) {
	entry := store.SearchLog{Person: id.Person, Query: text, Relaxed: relaxed, Latency: elapsed, Filters: map[string]string{}}
	for _, k := range []string{"repo", "attribute", "person", "harness", "since", "until", "limit"} {
		if v := strings.Join(q[k], ","); v != "" {
			entry.Filters[k] = v
		}
	}
	if sessionID := firstValue(q["session"]); sessionID != "" {
		sess, err := s.Store.GetSession(ctx, sessionID)
		switch {
		case err == nil && sess.Private && id.Owns(sess.Owner.Person):
			return
		case err == nil && id.Owns(sess.Owner.Person):
			entry.SessionID = sess.ID
		}
	}
	for _, h := range hits {
		key := h.ID
		if h.Chunk != "" {
			key = h.Chunk
		}
		entry.HitKeys, entry.HitSessions = append(entry.HitKeys, key), append(entry.HitSessions, h.SessionID)
	}
	if err := s.Store.LogSearch(ctx, entry); err != nil {
		s.Log.Warn("search log", "err", err)
	}
}

func firstValue(v []string) string {
	if len(v) == 0 {
		return ""
	}
	return v[0]
}

// noteSearchOpen records that the caller read a session, or a chunk of
// it, that one of their recent searches returned.
func (s *Server) noteSearchOpen(ctx context.Context, id auth.Identity, chunk, sessionID string) {
	opened, err := s.Store.RecordSearchOpen(ctx, id.Person, chunk, sessionID, openWindow)
	if err != nil {
		s.Log.Warn("search open", "err", err)
		return
	}
	if opened {
		s.Metrics.searchOpens.Inc()
	}
}

// indexLoop enables the trigram index when configured, then indexes the
// items written before chunked search, at start and every indexPoll,
// until ctx ends. Search works meanwhile: turns that are not chunked yet
// are searched by their old index.
func (s *Server) indexLoop(ctx context.Context) {
	if s.cfg.SearchTrigram {
		if ok, err := s.Store.EnableTrigram(ctx); err != nil {
			s.Log.Warn("trigram index", "err", err)
		} else if !ok {
			s.Log.Info("search runs without trigram index: pg_trgm is not available")
		}
	}
	ticker := time.NewTicker(indexPoll)
	defer ticker.Stop()
	for {
		for ctx.Err() == nil {
			n, err := s.Store.IndexBacklog(ctx, bodies{s}, indexBatch)
			s.Metrics.searchIndexed.Add(float64(n))
			if err != nil {
				s.Log.Warn("search index backlog", "err", err)
				break
			}
			if n == 0 {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
