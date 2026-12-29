package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
	"github.com/Agent-Barcamp/agent-barcamp/internal/textsearch"
	"github.com/Agent-Barcamp/agent-barcamp/internal/transcript"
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
		TSQuery: parsed.TSQuery(false), Clauses: parsed.Clauses(), Phrase: parsed.Phrase(),
		Fragments: parsed.Fragments(), FragmentClauses: parsed.FragmentClauses(), Repo: strings.Trim(q.Get("repo"), "/"),
		Person: q.Get("person"), Harness: q.Get("harness"), Room: q.Get("room"),
		ProseOnly: id.Service.OnlyProse(),
	}
	format := q.Get("format")
	if format != "" && format != "page" {
		writeError(w, http.StatusBadRequest, "bad_request", "format must be page or empty")
		return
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
	offset := 0
	if v := q.Get("offset"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > maxSearchOffset {
			writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("offset must be between 0 and %d", maxSearchOffset))
			return
		}
		offset = n
	}
	ctx := r.Context()
	run := &searchRun{s: s, rd: s.reader(ctx, id), id: id, seen: map[string]bool{}, rooms: map[string]bool{},
		turnHit: map[string]int{}}
	query.Own = run.rd.id.Owners()
	// one hit beyond the page tells whether there is a next one
	want := offset + limit + 1
	hits, err := run.collect(query, want)
	relaxed := false
	if err == nil && len(hits) < want && parsed.Relaxable() {
		// Too few items match every word: add those that match some.
		query.TSQuery = parsed.TSQuery(true)
		query.After, query.SkipRepos = nil, run.rd.unreadable()
		_, err = run.collect(query, want-len(hits))
		relaxed = len(run.hits) > len(hits)
		hits = run.hits
	}
	next := 0
	if len(hits) > offset+limit {
		next = offset + limit
	}
	hits = append([]api.SearchHit{}, hits[min(offset, len(hits)):min(offset+limit, len(hits))]...)
	if err == nil {
		err = s.Store.Snippets(ctx, parsed, hits)
	}
	if err == nil && query.ProseOnly {
		err = s.proseSnippets(ctx, parsed, hits)
	}
	if err == nil {
		err = s.labelHits(ctx, hits)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// the sessions whose transcripts the page shows, with their owners
	read := map[string]string{}
	for _, h := range hits {
		if h.Type != "message" && !id.Owns(h.Owner.Person) {
			read[h.SessionID] = h.Owner.Person
		}
	}
	if !s.logAccess(w, r, id, "search", read) {
		return
	}
	elapsed := time.Since(start)
	s.Metrics.searchDuration.WithLabelValues(strconv.FormatBool(relaxed)).Observe(elapsed.Seconds())
	s.logSearch(ctx, id, q, text, relaxed, hits, elapsed)
	if format == "page" {
		writeJSON(w, http.StatusOK, api.SearchPage{Hits: hits, NextOffset: next})
		return
	}
	if next > 0 {
		w.Header().Set("Barcamp-Next-Offset", strconv.Itoa(next))
	}
	writeJSON(w, http.StatusOK, hits)
}

// proseSnippets replaces the snippets of turn hits by ones of the prose of
// the chunk that matched, or of the turn when its chunks have changed since.
func (s *Server) proseSnippets(ctx context.Context, q textsearch.Query, hits []api.SearchHit) error {
	for i, h := range hits {
		if h.Type != "turn" {
			continue
		}
		hits[i].Snippet = ""
		turn, err := s.Store.GetTurn(ctx, h.SessionID, h.TurnSeq)
		if errors.Is(err, store.ErrNotFound) {
			continue // deleted since the search
		}
		if err != nil {
			return err
		}
		entries, err := turn.Entries(ctx, bodies{s})
		if err != nil {
			return err
		}
		var prose string
		for _, c := range textsearch.Chunks(transcript.Parts(entries)) {
			if api.ChunkID(h.SessionID, h.TurnSeq, c.Part, c.Byte) == h.Chunk {
				prose = c.Prose
				break
			}
		}
		if prose == "" {
			var texts []string
			for _, e := range transcript.Prose(entries) {
				texts = append(texts, e.Content)
			}
			prose = strings.Join(texts, "\n")
		}
		hits[i].Snippet = q.Highlight(prose, store.SnippetRunes)
	}
	return nil
}

// maxSearchOffset is the deepest a search pages: each page ranks and
// checks every hit before it again.
const maxSearchOffset = 900

// searchRun is the state of one search across its pages of candidates.
type searchRun struct {
	s  *Server
	rd *reader
	id auth.Identity
	// seen holds the keys of candidates already returned, and of the
	// turns that have a hit: a turn shows only its best chunk.
	seen  map[string]bool
	rooms map[string]bool
	// turnHit is the index of a session's turn hit: a session shows one,
	// its best chunk, which counts the session's other matching turns, so
	// that near-identical turns of one session do not bury the rest.
	turnHit map[string]int
	hits    []api.SearchHit
}

// collect pages through candidates until it has limit readable hits or
// has scanned the server's scan limit. Later pages skip the repositories
// found unreadable, so that one busy repository cannot use up the limit.
func (run *searchRun) collect(query store.SearchQuery, limit int) ([]api.SearchHit, error) {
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
			allowed, err := run.s.mayReadHit(run.rd, c, run.rooms)
			if err != nil {
				return nil, err
			}
			if !allowed {
				continue
			}
			run.seen[c.Key], run.seen[turn] = true, c.Type == "turn"
			if i, shown := run.turnHit[c.SessionID]; shown && c.Type == "turn" {
				run.hits[i].MoreInSession++
				continue
			}
			c.PeerContent = c.Owner.Person != run.id.Person
			c.Partial = c.Match == api.MatchSome
			if c.Type == "turn" {
				run.turnHit[c.SessionID] = len(run.hits)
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
// candidates: those of repo rooms for messages, and their own for turns
// and summaries.
func candidateRepos(cands []store.SearchCandidate) []string {
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		switch {
		case c.Type != "message":
			out = append(out, c.Repos...)
		case c.Room.Kind == api.RoomRepo:
			out = append(out, c.Room.Key)
		}
	}
	return out
}

// mayReadHit applies the permission rule to a search candidate, caching
// the answers per room; the reader caches those per repository.
func (s *Server) mayReadHit(rd *reader, c store.SearchCandidate, rooms map[string]bool) (bool, error) {
	if c.Type == "message" {
		if ok, cached := rooms[c.RoomID]; cached {
			return ok, nil
		}
		ok, err := rd.room(c.Room)
		rooms[c.RoomID] = ok
		return ok, err
	}
	return rd.transcript(c.Owner.Person, c.Repos, c.Unscoped)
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
