package server

import (
	"context"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

// overviewHistory adds the history of the scope asked for, without what out
// shows as pinned. A scope that a provider refuses to know has none.
func (s *Server) overviewHistory(rd *reader, sc api.Scope, sessionID string, before int64, out *api.ResponsibilityOverview) error {
	linked, err := s.linkedRepo(rd.ctx, rd.id, sessionID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(rd.ctx, resolveTimeout)
	defer cancel()
	sc, _, no, err := s.resolveScope(ctx, rd, sc, resolving{linked: linked})
	if err != nil || no != nil {
		return err
	}
	var pinned []string
	for _, p := range out.Pins {
		pinned = append(pinned, p.ID)
	}
	out.History, err = s.scopeHistory(rd, sc, linked, before, pinned)
	return err
}

// scopeHistory returns the history of a resolved scope, nil for a kind that
// has none and for a caller who may not read its repository, or its ticket by
// the task room rule with linked. Messages whose ids are in skip are left
// out.
func (s *Server) scopeHistory(rd *reader, sc api.Scope, linked string, before int64, skip []string) (*api.ScopeHistory, error) {
	var ok bool
	var err error
	switch {
	case sc.Kind.InRepo():
		ok, err = rd.repo(sc.Repo)
	case sc.Kind == api.ScopeTicket:
		ok, err = rd.ticket(sc.Key, linked)
	}
	if err != nil || !ok {
		return nil, err
	}
	out := &api.ScopeHistory{Messages: []api.ScopeNotice{}}
	msgs, err := s.scopeMessages(rd, sc, before, skip)
	if err != nil {
		return nil, err
	}
	if len(msgs) > s.scopePage {
		msgs = msgs[:s.scopePage]
		out.NextBefore = msgs[len(msgs)-1].Seq
	}
	for _, m := range msgs {
		out.Messages = append(out.Messages, scopeNotice(m))
	}
	past, err := s.Store.PastResponsibilities(rd.ctx, sc, candidateSessions)
	if err == nil {
		past, err = rd.visible(past)
	}
	if err != nil {
		return nil, err
	}
	if len(past) > api.MaxScopeClaims {
		past, out.MoreHeldBefore = past[:api.MaxScopeClaims], true
	}
	for _, p := range past {
		readable, err := rd.session(p.Session)
		if err != nil {
			return nil, err
		}
		out.HeldBefore = append(out.HeldBefore, api.PastHolder{Holder: holder(p.Session), Kind: p.Kind, Scope: p.Scope,
			Until: p.ExpiresAt, SessionReadable: readable})
	}
	return out, nil
}

// scopeMessages returns a page of the scope's messages in rooms the caller
// may read, and one more if there are more. A room found unreadable is left
// out of the next query, so that nothing in it shows in a page or its cursor.
func (s *Server) scopeMessages(rd *reader, sc api.Scope, before int64, skip []string) ([]store.RoomMessage, error) {
	readable := map[string]bool{}
	var hidden []string
	for {
		msgs, err := s.Store.ScopeMessages(rd.ctx, sc, before, hidden, skip, s.scopePage+1)
		if err != nil {
			return nil, err
		}
		known := len(hidden)
		for _, m := range msgs {
			if _, asked := readable[m.Room.ID]; asked {
				continue
			}
			ok, err := rd.room(m.Room)
			if err != nil {
				return nil, err
			}
			if readable[m.Room.ID] = ok; !ok {
				hidden = append(hidden, m.Room.ID)
			}
		}
		if len(hidden) == known {
			return msgs, nil
		}
	}
}
