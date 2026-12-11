package store

import (
	"context"
	"encoding/json"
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

const sessionColumns = `s.id, s.person, s.display_name, s.workstation_id, s.harness, s.harness_session_id,
	s.repo, s.attributes, s.state, s.private, s.started_at, s.ended_at, s.last_seen_at`

const sessionFrom = ` FROM sessions s`

// sessionFields are the scan targets of sessionColumns.
func sessionFields(s *Session) []any {
	return []any{&s.ID, &s.Owner.Person, &s.Owner.DisplayName, &s.WorkstationID,
		&s.Harness, &s.HarnessSessionID, &s.Repo, &s.Attributes, &s.State, &s.Private,
		&s.StartedAt, &s.EndedAt, &s.LastSeen}
}

// finish completes a scanned session: its attributes are never nil, and
// its name is the one its owner sees.
func (s *Session) finish() {
	if s.Attributes == nil {
		s.Attributes = []api.Attribute{}
	}
	s.SessionName = api.SessionName(s.Attributes, s.ID)
}

func scanSession(row pgx.Row) (Session, error) {
	var s Session
	err := row.Scan(sessionFields(&s)...)
	s.finish()
	return s, notFound(err)
}

func getSession(ctx context.Context, q querier, id string) (Session, error) {
	return scanSession(q.QueryRow(ctx, `SELECT `+sessionColumns+sessionFrom+` WHERE s.id = $1`, id))
}

// GetSession returns a session.
func (s *Store) GetSession(ctx context.Context, id string) (Session, error) {
	return getSession(ctx, s.pool, id)
}

// SessionNames returns the names of sessions as their readers see them,
// from the attributes visible to readers (api.SessionName).
func (s *Store) SessionNames(ctx context.Context, ids []string) (map[string]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, attributes FROM sessions WHERE id = ANY($1::uuid[])`, ids)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	var (
		id    string
		attrs []api.Attribute
	)
	_, err = pgx.ForEachRow(rows, []any{&id, &attrs}, func() error {
		out[id] = api.SessionName(api.ReaderAttributes(attrs), id)
		return nil
	})
	return out, err
}

// NewSession is a session to register. Its attributes are normalised
// (api.NormalizeAttributes).
type NewSession struct {
	Harness          api.Harness
	HarnessSessionID string
	Repo             string
	Attributes       []api.Attribute
}

// keptAttributes returns the attributes a session keeps: a private session
// keeps none derived from its transcript.
func keptAttributes(attrs []api.Attribute, private bool) ([]byte, error) {
	if private {
		attrs = api.WithoutTranscript(attrs)
	}
	if attrs == nil {
		attrs = []api.Attribute{}
	}
	return json.Marshal(attrs)
}

// RegisterSession creates the session, or revives it when the workstation
// registers the same harness session again (for example on resume).
func (s *Store) RegisterSession(ctx context.Context, ws Workstation, n NewSession) (Session, error) {
	attrs, err := keptAttributes(n.Attributes, false)
	if err != nil {
		return Session{}, err
	}
	var out Session
	err = s.tx(ctx, func(tx pgx.Tx) error {
		var id string
		err := tx.QueryRow(ctx, `INSERT INTO sessions
			(person, display_name, workstation_id, harness, harness_session_id, repo, attributes)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (workstation_id, harness, harness_session_id) DO UPDATE SET
				repo = excluded.repo, attributes = excluded.attributes,
				state = 'idle', ended_at = NULL, last_seen_at = now()
			RETURNING id`,
			ws.Person, ws.DisplayName, ws.ID, string(n.Harness), n.HarnessSessionID, n.Repo, attrs).Scan(&id)
		if err != nil {
			return err
		}
		if out, err = getSession(ctx, tx, id); err != nil {
			return err
		}
		if out.Private {
			// a revived private session
			if out, err = updateSession(ctx, tx, out, SessionUpdate{Attributes: &n.Attributes}); err != nil {
				return err
			}
		}
		return s.presenceEvent(ctx, tx, out)
	})
	return out, err
}

// SessionUpdate changes a session; nil fields stay. Attributes are
// normalised and replace the session's attributes.
type SessionUpdate struct {
	State      *api.SessionState
	Private    *bool
	Attributes *[]api.Attribute
}

func updateSession(ctx context.Context, tx pgx.Tx, before Session, upd SessionUpdate) (Session, error) {
	var state *string
	if upd.State != nil {
		v := string(*upd.State)
		state = &v
	}
	private := before.Private
	if upd.Private != nil {
		private = *upd.Private
	}
	attrs := before.Attributes
	if upd.Attributes != nil {
		attrs = *upd.Attributes
	}
	kept, err := keptAttributes(attrs, private)
	if err != nil {
		return Session{}, err
	}
	_, err = tx.Exec(ctx, `UPDATE sessions SET
			state = COALESCE($2, state),
			ended_at = CASE WHEN $2 = 'ended' THEN COALESCE(ended_at, now()) ELSE ended_at END,
			private = $3,
			attributes = $4,
			last_seen_at = now()
		WHERE id = $1`, before.ID, state, private, kept)
	if err != nil {
		return Session{}, err
	}
	return getSession(ctx, tx, before.ID)
}

// UpdateSession applies the set fields and counts as a heartbeat. A change
// of state emits a presence event.
func (s *Store) UpdateSession(ctx context.Context, id string, upd SessionUpdate) (Session, error) {
	var out Session
	err := s.tx(ctx, func(tx pgx.Tx) error {
		before, err := getSession(ctx, tx, id)
		if err != nil {
			return err
		}
		if out, err = updateSession(ctx, tx, before, upd); err != nil {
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
	return s.UpdateSession(ctx, id, SessionUpdate{State: &ended})
}

// presenceEvent records the session's presence. The event reaches the
// workstations of everyone sharing a room with it, so it carries only the
// attributes visible to readers.
func (s *Store) presenceEvent(ctx context.Context, tx pgx.Tx, sess Session) error {
	p := sess.Presence()
	p.Session.Attributes = api.ReaderAttributes(p.Session.Attributes)
	p.Session.SessionName = api.SessionName(p.Session.Attributes, p.Session.ID)
	_, err := s.insertEvent(ctx, tx, api.Event{Type: api.EventPresenceChanged, SessionID: sess.ID, Presence: &p},
		eventRef{SessionID: sess.ID})
	return err
}
