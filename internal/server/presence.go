package server

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
	"github.com/Agent-Barcamp/agent-barcamp/internal/transcript"
)

// handleThread answers a page of the thread of a message, its first message
// included, to whoever may read it.
func (s *Server) handleThread(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	msg, room, ok := s.readableMessage(w, r, id, r.PathValue("id"), "no such message")
	if !ok {
		return
	}
	limit, ok := pageLimit(w, r)
	if !ok {
		return
	}
	before, ok := beforeSeq(w, r)
	if !ok {
		return
	}
	after, ok := afterSeq(w, r)
	if !ok {
		return
	}
	var reader store.Session
	if v := r.URL.Query().Get("mark_read"); v != "" {
		if reader, ok = s.ownSession(w, r, id, v); !ok {
			return
		}
	}
	thread := msg.ThreadID
	if thread == "" {
		thread = msg.ID
	}
	// one more tells whether older messages exist
	msgs, err := s.Store.ListThreadMessages(r.Context(), room.ID, thread, before, after, limit+1)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	more := len(msgs) > limit
	page := historyPage(apiMessages(msgs[:min(len(msgs), limit)]), maxHistoryBytes)
	if more && !page.Truncated {
		page.Truncated, page.NextBefore = true, page.Messages[len(page.Messages)-1].Seq
	}
	if reader.ID != "" && len(page.Messages) > 0 {
		ids := make([]string, len(page.Messages))
		for i, m := range page.Messages {
			ids[i] = m.ID
		}
		if err := s.Store.MarkDelivered(r.Context(), id.Person, reader.ID, room.ID, ids); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, page)
}

// historyPage keeps the newest messages whose JSON fits into limit bytes.
// The newest message always stays, its body cut to fit when it alone is
// too long.
func historyPage(msgs []api.Message, limit int) api.MessagePage {
	page := api.MessagePage{Messages: []api.Message{}}
	size := 0
	for i, m := range msgs {
		n := jsonSize(m)
		if size+n > limit {
			if i == 0 {
				over := n - limit
				m.Body, _ = transcript.Cut(m.Body, max(len(m.Body)-over-32, 0)) // 32: room for "truncated":true
				m.Truncated = true
				page.Messages = append(page.Messages, m)
			}
			page.Truncated = true
			page.NextBefore = page.Messages[len(page.Messages)-1].Seq
			return page
		}
		size += n
		page.Messages = append(page.Messages, m)
	}
	return page
}

// jsonSize is the length of v in JSON.
func jsonSize(v any) int {
	data, _ := json.Marshal(v)
	return len(data)
}

// handleScopePresence lists the online sessions of a repository or a ticket:
// those that hold it, or something in the repository, and for a repository
// those working in it. session names the caller's session, whose repository
// reads tickets, as for the lookup.
func (s *Server) handleScopePresence(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	q := r.URL.Query()
	repo, ticket := q.Get("repo"), q.Get("ticket")
	if (repo == "") == (ticket == "") {
		writeError(w, http.StatusBadRequest, "bad_request", "set exactly one of repo and ticket")
		return
	}
	sc := api.Scope{Kind: api.ScopeRepo, Repo: repo}
	if ticket != "" {
		sc = api.Scope{Kind: api.ScopeTicket, Key: ticket}
	}
	sc, ok := s.scope(w, sc)
	if !ok {
		return
	}
	ctx := r.Context()
	linked, err := s.linkedRepo(ctx, id, q.Get("session"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rd := s.reader(ctx, id)
	rctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	sc, _, no, err := s.resolveScope(rctx, rd, sc, resolving{linked: linked})
	if err == nil && no == nil {
		no, err = s.unreadableScope(rd, sc, linked)
	}
	switch {
	case err != nil:
		s.fail(w, r, err)
		return
	case no != nil:
		writeError(w, no.status, no.code, no.reason)
		return
	}
	out, err := s.presence(rd, sc)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// unreadableScope refuses a repository or ticket scope the caller may not
// read.
func (s *Server) unreadableScope(rd *reader, sc api.Scope, linked string) (*refusal, error) {
	if sc.Kind == api.ScopeTicket {
		ok, err := rd.ticket(sc.Key, linked)
		if err != nil || ok {
			return nil, err
		}
		return unreadableTicket(), nil
	}
	ok, err := rd.repo(sc.Repo)
	if err != nil || ok {
		return nil, err
	}
	return s.forbiddenRepo(rd, linked, sc.Repo)
}

// presence is who is online for a scope the caller reads. Of a session they
// may not read, it shows what the lookup of the scope shows of a holder.
func (s *Server) presence(rd *reader, sc api.Scope) ([]api.Presence, error) {
	list, err := s.Store.ScopedResponsibilities(rd.ctx, []api.Scope{sc})
	if err == nil {
		list, err = rd.visible(list)
	}
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(list))
	for i, x := range list {
		ids[i] = x.Session.ID
	}
	sessions, err := s.Store.PresentSessions(rd.ctx, ids, sc.Repo, time.Now().Add(-offlineAfter))
	if err != nil {
		return nil, err
	}
	out := []api.Presence{}
	for _, sess := range sessions {
		readable, err := rd.session(sess)
		if err != nil {
			return nil, err
		}
		v := visibleSession(rd.id, sess)
		if !readable {
			v = api.Session{ID: v.ID, Owner: api.Principal{Person: v.Owner.Person, DisplayName: v.Owner.DisplayName},
				Harness: v.Harness, SessionHandle: v.SessionHandle, SessionName: v.SessionName,
				Attributes: []api.Attribute{}, State: v.State, StartedAt: v.StartedAt}
		}
		out = append(out, api.Presence{Session: v, LastSeen: sess.LastSeen})
	}
	return out, nil
}
