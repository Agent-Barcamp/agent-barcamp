package server

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

// registerListRoutes adds the endpoints that browse rooms, sessions and a
// person's own messages, as the web UI needs them.
func (s *Server) registerListRoutes(authed func(string, func(http.ResponseWriter, *http.Request, auth.Identity))) {
	authed("GET /api/v1/rooms/{id}", s.handleGetRoom)
	authed("GET /api/v1/sessions", s.handleListSessions)
	authed("GET /api/v1/sessions/count", s.handleCountSessions)
	authed("GET /api/v1/me/messages", s.handleMyMessages)
}

// pageLimit reads the limit query parameter: default 50, at most 200.
func pageLimit(w http.ResponseWriter, r *http.Request) (int, bool) {
	v := r.URL.Query().Get("limit")
	if v == "" {
		return 50, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		writeError(w, http.StatusBadRequest, "bad_request", "limit must be a positive number")
		return 0, false
	}
	return min(n, 200), true
}

// beforeSeq reads the before query parameter, a message seq.
func beforeSeq(w http.ResponseWriter, r *http.Request) (int64, bool) {
	v := r.URL.Query().Get("before")
	if v == "" {
		return 0, true
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 1 {
		writeError(w, http.StatusBadRequest, "bad_request", "before must be a message seq")
		return 0, false
	}
	return n, true
}

// afterSeq reads the after query parameter, a message seq or 0.
func afterSeq(w http.ResponseWriter, r *http.Request) (int64, bool) {
	v := r.URL.Query().Get("after")
	if v == "" {
		return 0, true
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "after must be a message seq")
		return 0, false
	}
	return n, true
}

// timeParam reads an RFC 3339 query parameter; missing is the zero time.
func timeParam(w http.ResponseWriter, r *http.Request, name string) (time.Time, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return time.Time{}, true
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", name+" must be an RFC 3339 time")
		return time.Time{}, false
	}
	return t, true
}

func apiMessages(msgs []store.Message) []api.Message {
	out := make([]api.Message, len(msgs))
	for i, m := range msgs {
		out[i] = m.Message
	}
	return out
}

func (s *Server) handleGetRoom(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	room, ok := s.readableRoom(w, r, id, r.PathValue("id"))
	if !ok {
		return
	}
	rooms, err := s.withOnline(r.Context(), []store.Room{room})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, rooms[0])
}

// sessionFilter reads the query parameters that select sessions. It answers
// the request itself when it returns false.
func sessionFilter(w http.ResponseWriter, r *http.Request, id auth.Identity) (store.SessionFilter, bool) {
	attrs, ok := attributeParams(w, r)
	if !ok {
		return store.SessionFilter{}, false
	}
	q := r.URL.Query()
	f := store.SessionFilter{
		Repo: strings.Trim(q.Get("repo"), "/"), Person: q.Get("person"),
		Attributes: attrs, Own: id.Owners(), AwayBefore: time.Now().Add(-offlineAfter),
	}
	for _, v := range q["state"] {
		switch st := api.SessionState(v); st {
		case api.StateIdle, api.StateBusy, api.StateAway, api.StateEnded:
			f.States = append(f.States, st)
		default:
			writeError(w, http.StatusBadRequest, "bad_request", "state must be idle, busy, away or ended")
			return f, false
		}
	}
	return f, true
}

// handleListSessions lists the sessions the caller may read, the most
// recently started first, filtered by repository, attributes, person and
// state.
func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	limit, ok := pageLimit(w, r)
	if !ok {
		return
	}
	before, ok := timeParam(w, r, "before")
	if !ok {
		return
	}
	f, ok := sessionFilter(w, r, id)
	if !ok {
		return
	}
	f.Before, f.Limit = before, limit
	rd := s.reader(r.Context(), id)
	out := []api.Session{}
	// Permission filtering happens after the query, so fetch further
	// batches while they are full; a few batches bound the work.
	for range 5 {
		batch, err := s.Store.ListSessions(r.Context(), f)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		for _, sess := range batch {
			ok, err := rd.session(sess)
			if err != nil {
				s.fail(w, r, err)
				return
			}
			if ok && len(out) < limit {
				out = append(out, visibleSession(id, sess))
			}
		}
		if len(batch) < f.Limit || len(out) >= limit {
			break
		}
		f.Before = batch[len(batch)-1].StartedAt
	}
	writeJSON(w, http.StatusOK, out)
}

// handleCountSessions counts the sessions the list would return without
// paging. It asks the access provider once per repository, however many
// sessions share it.
func (s *Server) handleCountSessions(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	f, ok := sessionFilter(w, r, id)
	if !ok {
		return
	}
	groups, err := s.Store.CountSessions(r.Context(), f)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rd := s.reader(r.Context(), id)
	// ask for all repositories at once, which prefetch does concurrently
	if !s.isOperator(id) {
		var repos []string
		for _, g := range groups {
			if !id.Owns(g.Owner.Person) {
				repos = append(repos, sessionRepos(g.Session)...)
			}
		}
		if err := rd.prefetch(repos); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	var out api.SessionCount
	for _, g := range groups {
		ok, err := rd.session(g.Session)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if ok {
			out.Count += g.Count
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// handleMyMessages lists the messages the caller and their sessions wrote.
func (s *Server) handleMyMessages(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	limit, ok := pageLimit(w, r)
	if !ok {
		return
	}
	before, ok := beforeSeq(w, r)
	if !ok {
		return
	}
	msgs, err := s.Store.ListMessagesByAuthor(r.Context(), id.Person, before, limit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, apiMessages(msgs))
}
