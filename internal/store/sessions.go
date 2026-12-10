package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// Session is a stored session.
type Session struct {
	api.Session
	WorkstationID string
	LastSeen      time.Time
}

// Presence returns the session as others see it.
func (s Session) Presence() api.Presence {
	return api.Presence{Session: s.Session, LastSeen: s.LastSeen}
}

const sessionColumns = `s.id, s.person, s.display_name, s.workstation_id, w.name, s.harness, s.harness_session_id,
	s.repo, s.branch, s.ticket, s.state, s.private, s.started_at, s.ended_at, s.last_seen_at`

const sessionFrom = ` FROM sessions s JOIN workstations w ON w.id = s.workstation_id`

func scanSession(row pgx.Row) (Session, error) {
	var s Session
	err := row.Scan(&s.ID, &s.Owner.Person, &s.Owner.DisplayName, &s.WorkstationID, &s.Workstation,
		&s.Harness, &s.HarnessSessionID, &s.Repo, &s.Branch, &s.Ticket, &s.State, &s.Private,
		&s.StartedAt, &s.EndedAt, &s.LastSeen)
	return s, notFound(err)
}

func getSession(ctx context.Context, q querier, id string) (Session, error) {
	return scanSession(q.QueryRow(ctx, `SELECT `+sessionColumns+sessionFrom+` WHERE s.id = $1`, id))
}

// GetSession returns a session.
func (s *Store) GetSession(ctx context.Context, id string) (Session, error) {
	return getSession(ctx, s.pool, id)
}

// RegisterSession creates the session, or revives it when the workstation
// registers the same harness session again (for example on resume).
func (s *Store) RegisterSession(ctx context.Context, ws Workstation, req api.RegisterSessionRequest) (Session, error) {
	var out Session
	err := s.tx(ctx, func(tx pgx.Tx) error {
		var id string
		err := tx.QueryRow(ctx, `INSERT INTO sessions
			(person, display_name, workstation_id, harness, harness_session_id, repo, branch, ticket)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (workstation_id, harness, harness_session_id) DO UPDATE SET
				repo = excluded.repo, branch = excluded.branch, ticket = excluded.ticket,
				state = 'idle', ended_at = NULL, last_seen_at = now()
			RETURNING id`,
			ws.Person, ws.DisplayName, ws.ID, string(req.Harness), req.HarnessSessionID,
			req.Repo, req.Branch, req.Ticket).Scan(&id)
		if err != nil {
			return err
		}
		if out, err = getSession(ctx, tx, id); err != nil {
			return err
		}
		return s.presenceEvent(ctx, tx, out)
	})
	return out, err
}

// UpdateSession applies the set fields and counts as a heartbeat. A change
// of state emits a presence event.
func (s *Store) UpdateSession(ctx context.Context, id string, upd api.UpdateSessionRequest) (Session, error) {
	var out Session
	err := s.tx(ctx, func(tx pgx.Tx) error {
		before, err := getSession(ctx, tx, id)
		if err != nil {
			return err
		}
		var state *string
		if upd.State != nil {
			v := string(*upd.State)
			state = &v
		}
		_, err = tx.Exec(ctx, `UPDATE sessions SET
				state = COALESCE($2, state),
				ended_at = CASE WHEN $2 = 'ended' THEN COALESCE(ended_at, now()) ELSE ended_at END,
				private = COALESCE($3, private),
				branch = COALESCE($4, branch),
				ticket = COALESCE($5, ticket),
				last_seen_at = now()
			WHERE id = $1`, id, state, upd.Private, upd.Branch, upd.Ticket)
		if err != nil {
			return err
		}
		if out, err = getSession(ctx, tx, id); err != nil {
			return err
		}
		if out.State != before.State {
			return s.presenceEvent(ctx, tx, out)
		}
		return nil
	})
	return out, err
}

// EndSession ends a session.
func (s *Store) EndSession(ctx context.Context, id string) (Session, error) {
	ended := api.StateEnded
	return s.UpdateSession(ctx, id, api.UpdateSessionRequest{State: &ended})
}

func (s *Store) presenceEvent(ctx context.Context, tx pgx.Tx, sess Session) error {
	p := sess.Presence()
	_, err := s.insertEvent(ctx, tx, api.Event{Type: api.EventPresenceChanged, SessionID: sess.ID, Presence: &p},
		eventRef{SessionID: sess.ID})
	return err
}
