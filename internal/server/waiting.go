package server

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

// What a session is given for coming to hold a scope, after the request that
// made it hold it: the questions that wait for a holder, and, without
// touching anything, the pins about what it declares or shows.

// startPins bounds the pins about its whole repository that a session is told
// of when it starts there.
const startPins = 5

// cameToHold hands a session that declared or touched scopes the questions
// that wait for them, in the background so that the request is not delayed.
func (s *Server) cameToHold(ctx context.Context, sessionID string, scopes []api.Scope) {
	ctx = context.WithoutCancel(ctx)
	s.standingJobs.Go(func() {
		ctx, cancel := context.WithTimeout(ctx, standingTimeout)
		defer cancel()
		if err := s.handOutWaiting(ctx, sessionID, scopes); err != nil {
			s.Log.Warn("handing out waiting questions failed", "session", sessionID, "err", err)
		}
	})
}

// handOutWaiting hands out the questions that wait for what a session holds.
// Each is resolved as if it were posted now, by what its asker may see.
func (s *Server) handOutWaiting(ctx context.Context, sessionID string, scopes []api.Scope) error {
	if len(scopes) == 0 {
		return nil
	}
	questions, err := s.Store.WaitingQuestions(ctx, scopes)
	if err != nil {
		return err
	}
	var errs []error
	for _, q := range questions {
		asker, err := s.Store.GetSession(ctx, q.Author.SessionID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		ws, err := s.Store.GetWorkstation(ctx, asker.WorkstationID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if _, err := s.handOut(ctx, s.reader(ctx, s.identityOf(ws)), q, sessionID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// handOut gives a waiting question to one of the sessions it would wake if
// sender posted it now, preferring the session prefer, and returns that
// session, or nil when it went to none.
func (s *Server) handOut(ctx context.Context, sender *reader, q store.RoomMessage, prefer string) (*api.ReachedSession, error) {
	p := s.scopeReader(sender, q.Room, q.Kind, q.Author.SessionID, *q.Scope)
	members, err := s.Store.Members(ctx, q.Room.ID, time.Time{})
	if err != nil {
		return nil, err
	}
	list, err := s.Store.ScopedResponsibilities(ctx, []api.Scope{*q.Scope})
	if err != nil {
		return nil, err
	}
	out, err := p.resolve(list, members)
	if err != nil || len(out) == 0 {
		return nil, err
	}
	i := max(slices.IndexFunc(out, func(d api.Delivery) bool { return d.SessionID == prefer }), 0)
	ok, err := s.Store.HandOut(ctx, q.ID, out[i])
	if err != nil || !ok {
		return nil, err
	}
	// resolve names the reached sessions in the order of their deliveries
	return &p.reach.Sessions[i], nil
}

// tellPins delivers to a session the live pins about exactly the scopes it
// newly shows that it was not told of, of its whole repository only the
// newest startPins.
func (s *Server) tellPins(rd *reader, sess store.Session, scopes []api.Scope) error {
	var repo, others []api.Scope
	for _, sc := range scopes {
		if sc.Kind == api.ScopeRepo {
			repo = append(repo, sc)
		} else {
			others = append(others, sc)
		}
	}
	return errors.Join(s.tellPinsAbout(rd, sess, repo, startPins), s.tellPinsAbout(rd, sess, others, api.MaxScopeNotices))
}

func (s *Server) tellPinsAbout(rd *reader, sess store.Session, scopes []api.Scope, limit int) error {
	if len(scopes) == 0 {
		return nil
	}
	p := store.PinScopes{Scopes: scopes}
	rooms, err := s.readablePinRooms(rd, p)
	if err != nil || len(rooms) == 0 {
		return err
	}
	// some more, as the session's own do not count
	pins, err := s.Store.LivePins(rd.ctx, p, rooms, limit+api.MaxScopeNotices)
	if err != nil {
		return err
	}
	pins = slices.DeleteFunc(pins, func(x store.RoomMessage) bool { return x.Author.SessionID == sess.ID })
	pins = pins[:min(len(pins), limit)]
	// oldest first, as they were written
	for _, pin := range slices.Backward(pins) {
		msg := pin.Message
		if err := s.Store.TellPin(rd.ctx, msg, api.Delivery{SessionID: sess.ID, Urgency: api.UrgencyBoundary,
			Reason: api.ReasonScope}); err != nil {
			return err
		}
	}
	return nil
}
