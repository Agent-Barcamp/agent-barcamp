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
	s.repo, s.repos, s.attributes, s.state, s.private, s.started_at, s.ended_at, s.last_seen_at, (SELECT handle FROM session_handles WHERE session_id=s.id)`

const sessionFrom = ` FROM sessions s`

// sessionFields are the scan targets of sessionColumns.
func sessionFields(s *Session) []any {
	return []any{&s.ID, &s.Owner.Person, &s.Owner.DisplayName, &s.WorkstationID,
		&s.Harness, &s.HarnessSessionID, &s.Repo, &s.Repos, &s.Attributes, &s.State, &s.Private,
		&s.StartedAt, &s.EndedAt, &s.LastSeen, &s.SessionHandle}
}

// finish completes a scanned session: its attributes are never nil, and
// its name is the one its owner sees.
func (s *Session) finish() {
	if s.Attributes == nil {
		s.Attributes = []api.Attribute{}
	}
	if len(s.Repos) == 0 {
		s.Repos = nil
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

// stoppedUntil selects when the session of the id came back, if the message
// sent at the time sent falls into its last stop.
func stoppedUntil(id, sent string) string {
	return `(SELECT revived_at FROM sessions WHERE id = ` + id + ` AND ` + sent + ` >= stopped_at AND ` + sent + ` < revived_at)`
}

// StoppedUntil returns when a session came back from the stop during which
// sent lies, and nil when it lies in none.
func (s *Store) StoppedUntil(ctx context.Context, id string, sent time.Time) (*time.Time, error) {
	var until *time.Time
	err := s.pool.QueryRow(ctx, `SELECT `+stoppedUntil("$1", "$2"), id, sent).Scan(&until)
	return until, err
}

// SessionLabel is how readers see a session in lists: its name, ticket,
// state and when it was last heard from.
type SessionLabel struct {
	Handle   string
	Name     string
	Ticket   string
	State    api.SessionState
	LastSeen time.Time
}

// SessionLabels returns the names of sessions as their readers see them,
// from the attributes visible to readers (api.SessionName), and their
// stored states.
func (s *Store) SessionLabels(ctx context.Context, ids []string) (map[string]SessionLabel, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, attributes, state, last_seen_at, handle FROM sessions JOIN session_handles ON session_id=id WHERE id = ANY($1::uuid[])`, ids)
	if err != nil {
		return nil, err
	}
	out := map[string]SessionLabel{}
	var (
		id, handle string
		attrs      []api.Attribute
		state      api.SessionState
		lastSeen   time.Time
	)
	_, err = pgx.ForEachRow(rows, []any{&id, &attrs, &state, &lastSeen, &handle}, func() error {
		readers := api.ReaderAttributes(attrs)
		out[id] = SessionLabel{Handle: handle, Name: api.SessionName(readers, id), Ticket: api.Ticket(readers), State: state, LastSeen: lastSeen}
		return nil
	})
	return out, err
}

// MessageContext is where a message stands: the root of its thread for a
// reply, and what it is about (api.Message).
type MessageContext struct {
	ThreadID string
	About    *api.Scope
	Direct   bool
}

// MessageContexts returns the contexts of the messages.
func (s *Store) MessageContexts(ctx context.Context, ids []string) (map[string]MessageContext, error) {
	msgs, err := collectMessages(s.pool.Query(ctx, `SELECT `+messageColumns+` FROM messages
		WHERE id = ANY($1::uuid[])`, ids))
	out := map[string]MessageContext{}
	for _, m := range msgs {
		out[m.ID] = MessageContext{ThreadID: m.ThreadID, About: m.About, Direct: m.Direct}
	}
	return out, err
}

// PresentSessions returns, oldest first, the sessions of ids, and with repo
// set those working in it, that run and were heard from since since. Private
// ones and those of people with chat off are left out.
func (s *Store) PresentSessions(ctx context.Context, ids []string, repo string, since time.Time) ([]Session, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+sessionColumns+sessionFrom+`
		WHERE (s.id = ANY($1::uuid[]) OR $2 <> '' AND s.repo = $2)
			AND s.ended_at IS NULL AND s.last_seen_at >= $3 AND NOT s.private
			AND NOT EXISTS (SELECT 1 FROM preferences p WHERE p.person = s.person AND NOT p.chat)
		ORDER BY s.started_at`, nonNil(ids), repo, since)
	return collectSessions(rows, err)
}

func collectSessions(rows pgx.Rows, err error) ([]Session, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Session, error) { return scanSession(r) })
}

// NewSession is a session to register. Its attributes are normalised
// (api.NormalizeAttributes).
type NewSession struct {
	Harness          api.Harness
	HarnessSessionID string
	Repo             string
	Attributes       []api.Attribute
}

// keptAttributes returns the attributes a session keeps: a private session,
// and one with a turn held for review, keep none derived from the
// transcript, so that its name never shows what the turn holds.
func keptAttributes(attrs []api.Attribute, withoutTranscript bool) ([]byte, error) {
	if withoutTranscript {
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
			(person, display_name, workstation_id, harness, harness_session_id, repo, repos, attributes)
			VALUES ($1, $2, $3, $4, $5, $6, `+addRepos("'{}'", "ARRAY[$6]")+`, $7)
			ON CONFLICT (workstation_id, harness, harness_session_id) DO UPDATE SET
				repo = excluded.repo, repos = `+addRepos("sessions.repos", "excluded.repos")+`,
				attributes = excluded.attributes,
				stopped_at = COALESCE(sessions.ended_at, sessions.stopped_at),
				revived_at = CASE WHEN sessions.ended_at IS NULL THEN sessions.revived_at ELSE now() END,
				state = 'idle', ended_at = NULL, last_seen_at = now()
			RETURNING id`,
			ws.Person, ws.DisplayName, ws.ID, string(n.Harness), n.HarnessSessionID, n.Repo, attrs).Scan(&id)
		if err != nil {
			return err
		}
		if out, err = getSession(ctx, tx, id); err != nil {
			return err
		}
		held, err := hasHeldTurn(ctx, tx, id)
		if err != nil {
			return err
		}
		if out.Private || held {
			// a revived private session, or one with a held turn
			if out, err = updateSession(ctx, tx, out, SessionUpdate{Attributes: &n.Attributes}); err != nil {
				return err
			}
		}
		return s.presenceEvent(ctx, tx, out)
	})
	return out, err
}

// hasHeldTurn reports whether the server's re-scan holds a turn of the
// session for review.
func hasHeldTurn(ctx context.Context, tx pgx.Tx, sessionID string) (bool, error) {
	var held bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM turns WHERE session_id = $1 AND scan_state = 'hit')`,
		sessionID).Scan(&held)
	return held, err
}

// withholdTranscriptAttributes drops a session's attributes derived from
// the transcript once a turn of it is held, and tells those who see it.
func (s *Store) withholdTranscriptAttributes(ctx context.Context, tx pgx.Tx, sessionID string) error {
	before, err := getSession(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	kept := api.WithoutTranscript(before.Attributes)
	if len(kept) == len(before.Attributes) {
		return nil
	}
	data, err := keptAttributes(kept, true)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE sessions SET attributes = $2 WHERE id = $1`, sessionID, data); err != nil {
		return err
	}
	after, err := getSession(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	return s.presenceEvent(ctx, tx, after)
}

// SessionUpdate changes a session; nil fields stay. Attributes are
// normalised and replace the session's attributes. Repo is the repository
// the session works in now, which joins its repositories.
type SessionUpdate struct {
	State      *api.SessionState
	Private    *bool
	Attributes *[]api.Attribute
	Repo       *string
}

// addRepos is the SQL expression of the text arrays a and b joined, without
// empty values and duplicates, sorted.
func addRepos(a, b string) string {
	return `ARRAY(SELECT DISTINCT r FROM unnest(` + a + `::text[] || ` + b + `::text[]) r WHERE r <> '' ORDER BY r)`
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
	held, err := hasHeldTurn(ctx, tx, before.ID)
	if err != nil {
		return Session{}, err
	}
	kept, err := keptAttributes(attrs, private || held)
	if err != nil {
		return Session{}, err
	}
	repo := before.Repo
	if upd.Repo != nil {
		repo = *upd.Repo
	}
	// a heartbeat revives a session the server stopped for its silence, and
	// no other ended one. The row decides, as an end may commit meanwhile
	_, err = tx.Exec(ctx, `UPDATE sessions SET
			state = CASE WHEN $2 = 'ended' OR ended_at IS NULL OR ended_at = silent_end
				THEN COALESCE($2, state) ELSE state END,
			ended_at = CASE WHEN $2 = 'ended' THEN COALESCE(ended_at, now())
				WHEN $2 IS NOT NULL AND ended_at = silent_end THEN NULL ELSE ended_at END,
			silent_end = CASE WHEN $2 IS NULL THEN silent_end END,
			stopped_at = CASE WHEN $2 <> 'ended' AND ended_at = silent_end THEN ended_at ELSE stopped_at END,
			revived_at = CASE WHEN $2 <> 'ended' AND ended_at = silent_end THEN now() ELSE revived_at END,
			private = $3,
			attributes = $4,
			repo = $5,
			repos = `+addRepos("repos", "ARRAY[$5]")+`,
			last_seen_at = now()
		WHERE id = $1`, before.ID, state, private, kept, repo)
	if err != nil {
		return Session{}, err
	}
	// a private session keeps nothing derived, and an ended one nothing that
	// ends with it
	if ended := upd.State != nil && *upd.State == api.StateEnded; private || ended {
		if _, err := tx.Exec(ctx, `DELETE FROM responsibilities r WHERE session_id = $1
			AND (($2 AND origin <> 'declared') OR ($3 AND `+endsWithSession+`))`, before.ID, private, ended); err != nil {
			return Session{}, err
		}
	}
	return getSession(ctx, tx, before.ID)
}

// UpdateSession applies the set fields and counts as a heartbeat. A change
// of state or repository emits a presence event.
func (s *Store) UpdateSession(ctx context.Context, id string, upd SessionUpdate) (Session, error) {
	var out Session
	err := s.tx(ctx, func(tx pgx.Tx) error {
		// locked, so that before is what the update changes: an end or a
		// silent stop cannot slip in between
		if _, err := tx.Exec(ctx, `SELECT FROM sessions WHERE id = $1 FOR NO KEY UPDATE`, id); err != nil {
			return err
		}
		before, err := getSession(ctx, tx, id)
		if err != nil {
			return err
		}
		if out, err = updateSession(ctx, tx, before, upd); err != nil {
			return err
		}
		if out.State != before.State || out.Repo != before.Repo {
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

// silentBatch bounds the sessions one transaction stops, so that a backlog
// does not hold the event lock for long.
const silentBatch = 100

// EndSilentSessions stops the sessions not heard from for silence, as of
// when they were last heard from. Unlike an end by its helper, a session
// keeps what ends with it, hidden until a heartbeat or a resume revives it.
func (s *Store) EndSilentSessions(ctx context.Context, silence time.Duration) error {
	for {
		var ids []string
		err := s.tx(ctx, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `UPDATE sessions SET state = 'ended', ended_at = last_seen_at, silent_end = last_seen_at
				WHERE id IN (SELECT id FROM sessions WHERE ended_at IS NULL AND last_seen_at < now() - $1::interval
					LIMIT $2 FOR NO KEY UPDATE SKIP LOCKED)
				RETURNING id`, silence, silentBatch)
			if err != nil {
				return err
			}
			if ids, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
				return err
			}
			// only those who share a room with a session hear of its end
			rows, err = tx.Query(ctx, `SELECT `+sessionColumns+sessionFrom+` WHERE s.id = ANY($1::uuid[])
				AND EXISTS (SELECT 1 FROM memberships mine
					JOIN memberships theirs ON theirs.room_id = mine.room_id AND theirs.session_id <> mine.session_id
					JOIN sessions o ON o.id = theirs.session_id
					WHERE mine.session_id = s.id AND o.ended_at IS NULL AND o.last_seen_at >= now() - $2::interval)`,
				ids, silence)
			if err != nil {
				return err
			}
			heard, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Session, error) { return scanSession(r) })
			if err != nil {
				return err
			}
			for _, sess := range heard {
				if err := s.presenceEvent(ctx, tx, sess); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil || len(ids) < silentBatch {
			return err
		}
	}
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
