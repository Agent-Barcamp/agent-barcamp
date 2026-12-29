package server

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/providers"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

// A session holds its repository, and the branch, ticket and merge request
// its attributes show, as working_on from the start: they stand while it
// shows them. The repository is the server's to derive, as a session's
// repository is a field of its own. Which attribute is a branch or a merge
// request the server cannot tell, so the helper reports those as scopes.
//
// They are recorded after the request is answered, so that no provider
// delays or fails a registration or heartbeat; every heartbeat records them
// again, which makes up for what one could not. What the session is given
// for holding something new (cameToHold) follows there.

// standingTimeout bounds the recording of one session's standing
// responsibilities.
const standingTimeout = 15 * time.Second

// standingRequest is what a session's standing responsibilities are to be
// recorded from.
type standingRequest struct {
	id auth.Identity
	// scopes are those the helper reported, nil when it reported none.
	scopes *[]api.Scope
	// returned is set for a session that registers, or was stopped or away:
	// what it held before counts again.
	returned bool
}

// recordStanding records a session's standing responsibilities in the
// background. One recording runs per session at a time, so that the last
// report wins.
func (s *Server) recordStanding(ctx context.Context, id auth.Identity, sessionID string, scopes *[]api.Scope, returned bool) {
	s.standingMu.Lock()
	defer s.standingMu.Unlock()
	next := &standingRequest{id: id, scopes: scopes, returned: returned}
	waiting, running := s.standing[sessionID]
	if waiting != nil {
		next.returned = returned || waiting.returned
		if scopes == nil {
			next.scopes = waiting.scopes
		}
	}
	s.standing[sessionID] = next
	if running {
		return
	}
	ctx = context.WithoutCancel(ctx)
	s.standingJobs.Go(func() {
		for {
			s.standingMu.Lock()
			req := s.standing[sessionID]
			if req == nil {
				delete(s.standing, sessionID)
				s.standingMu.Unlock()
				return
			}
			s.standing[sessionID] = nil
			s.standingMu.Unlock()
			ctx, cancel := context.WithTimeout(ctx, standingTimeout)
			if err := s.setStanding(ctx, sessionID, req); err != nil {
				s.Log.Warn("recording standing responsibilities failed", "session", sessionID, "err", err)
			}
			cancel()
		}
	})
}

func (s *Server) setStanding(ctx context.Context, sessionID string, req *standingRequest) error {
	sess, err := s.Store.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	st := store.Standing{Repo: sess.Repo, Reported: req.scopes != nil, TouchTerm: s.touchTerm()}
	off, err := s.chatOff(ctx, req.id.Person)
	if err != nil {
		return err
	}
	// with chat off a person holds nothing
	if off {
		st.Reported = true
		_, err := s.Store.SetStanding(ctx, sessionID, st)
		return err
	}
	var scopes []api.Scope
	if sess.Repo != "" {
		scopes = append(scopes, api.Scope{Kind: api.ScopeRepo, Repo: sess.Repo})
	}
	if req.scopes != nil {
		for _, sc := range (*req.scopes)[:min(len(*req.scopes), api.MaxScopes)] {
			switch sc.Kind {
			case api.ScopeBranch, api.ScopeMergeRequest, api.ScopeTicket:
				scopes = append(scopes, sc)
			}
		}
	}
	rd := s.reader(ctx, req.id)
	// bounds the providers alone, so that what they did say is still recorded
	rctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	for _, sc := range scopes {
		checked, no := s.checkScope(sc)
		if no != nil || slices.ContainsFunc(st.Add, func(n store.NewResponsibility) bool { return n.Scope == checked }) {
			continue
		}
		no, err := s.mayTake(rctx, rd, sess, checked, false)
		switch {
		case err != nil:
			s.Log.Warn("scope check failed", "kind", checked.Kind, "err", err)
			st.Keep = append(st.Keep, checked)
		case no == nil:
			checked = s.spelled(rctx, checked)
			st.Add = append(st.Add, store.NewResponsibility{Scope: checked, Kind: api.WorkingOn, LinkedRepo: sess.Repo,
				ExpiresAt: time.Now().Add(s.maxTerm())})
		}
	}
	added, err := s.Store.SetStanding(ctx, sessionID, st)
	if err != nil {
		return err
	}
	var linking []error
	for _, n := range st.Add {
		if n.Scope.Kind == api.ScopeTicket {
			linking = append(linking, s.linkTicket(rctx, rd, sess, n.Scope.Key, req.returned))
		}
	}
	holds := added
	if req.returned {
		list, err := s.Store.SessionResponsibilities(ctx, sessionID)
		if err != nil {
			return err
		}
		holds = nil
		for _, r := range list {
			holds = append(holds, r.Scope)
		}
	}
	return errors.Join(append(linking, s.handOutWaiting(ctx, sessionID, holds), s.tellPins(rd, sess, added))...)
}

// linkTicket links the session's repository to a ticket it holds, as joining
// the ticket's room does (ticketRoom), which helpers from 0.17.0 no longer
// do. A linked one is left alone, but for a session that returned: that
// reopens a room closed for idleness.
func (s *Server) linkTicket(ctx context.Context, rd *reader, sess store.Session, key string, returned bool) error {
	if sess.Repo == "" {
		return nil
	}
	if !returned {
		if linked, err := s.Store.RepoLinked(ctx, key, sess.Repo); err != nil || linked {
			return err
		}
	}
	_, err := s.ticketRoom(ctx, rd, sess, key)
	// what joining refuses is not linked
	if errors.Is(err, errForbidden) || errors.Is(err, errUnknown) || errors.Is(err, store.ErrRoomClosed) {
		return nil
	}
	return err
}

// spelled writes a scope the session may take as its provider does, which
// resolved scopes are matched against (resolveScope). One that the provider
// cannot say stays as it is.
func (s *Server) spelled(ctx context.Context, sc api.Scope) api.Scope {
	switch {
	case sc.Kind.InRepo():
		sc.Repo, _ = s.spelledRepo(ctx, sc.Repo)
	case sc.Kind == api.ScopeTicket:
		// the provider may file it under another key
		if task, err := s.Tasks.Lookup(ctx, sc.Key); err == nil && providers.ValidKey(s.Tasks, task.Key) {
			sc.Key = task.Key
		}
	}
	return sc
}

// WaitStanding returns once the standing responsibilities of the requests
// answered so far are recorded, and what sessions came to hold is followed
// up.
func (s *Server) WaitStanding() { s.standingJobs.Wait() }
