package store

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// What waits for a person: inboxes and the activity feed.
// The store selects candidates; the server applies the permission rule.

// inboxChanged tells the people whose inbox a new or deleted message
// changes: those a question asks (askedPeople), and for an answer in a
// thread its author and the people the thread's questions ask, as an
// answer settles them.
func (s *Store) inboxChanged(ctx context.Context, tx pgx.Tx, room Room, msg Message) error {
	var people []string
	switch {
	case msg.Kind == api.KindQuestion:
		asked, err := askedPeople(ctx, tx, room, msg)
		if err != nil {
			return err
		}
		people = asked
	case msg.Kind == api.KindAnswer && msg.ThreadID != "":
		people = []string{msg.Author.Person}
		questions, err := collectMessages(tx.Query(ctx, `SELECT `+messageColumns+` FROM messages
			WHERE (messages.id = $1 OR messages.thread_id = $1) AND messages.kind = 'question'
				AND messages.retracted_at IS NULL`, msg.ThreadID))
		if err != nil {
			return err
		}
		for _, q := range questions {
			asked, err := askedPeople(ctx, tx, room, q)
			if err != nil {
				return err
			}
			for _, p := range asked {
				if !slices.Contains(people, p) {
					people = append(people, p)
				}
			}
		}
	}
	for _, p := range people {
		if p == "" {
			continue
		}
		if err := s.inboxEvent(ctx, tx, p); err != nil {
			return err
		}
	}
	return nil
}

// askedPeople returns the owners monitoring the addressed sessions.
// Two sessions of the same owner can ask each other questions.
func askedPeople(ctx context.Context, tx pgx.Tx, room Room, msg Message) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT s.person FROM sessions s
 WHERE s.state <> 'ended' AND s.id::text <> $4
 AND (s.id::text = ANY($3) OR s.id = ANY($5::uuid[]) OR ($1 AND EXISTS (
 SELECT FROM memberships m WHERE m.room_id=$2 AND m.session_id=s.id)))`,
		room.Kind == api.RoomDirect, room.ID, append(nonNil(msg.Mentions), msg.ToSessionID), msg.Author.SessionID,
		nonNil(msg.ScopedTo))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// inboxEvent tells a person's workstations that their inbox changed. The
// server adds the count when it sends the event.
func (s *Store) inboxEvent(ctx context.Context, tx pgx.Tx, person string) error {
	_, err := s.insertEvent(ctx, tx, api.Event{Type: api.EventInboxChanged}, eventRef{Person: person})
	return err
}

// InboxQuestion is a question that may ask a person, with its room.
type InboxQuestion struct {
	Message
	Room Room
	// DismissedAt is when the person dismissed the question, for
	// dismissed questions.
	DismissedAt *time.Time
	// StoppedUntil is set for a question sent while the selected session was
	// stopped, to when it came back.
	StoppedUntil *time.Time
}

// InboxFilter selects the questions of an inbox.
type InboxFilter struct {
	Person  string
	Session string
	// SeenSince skips the sessions last heard from before it.
	SeenSince time.Time
	// Dismissed selects the questions the person dismissed since
	// DismissedSince instead of the open ones.
	Dismissed      bool
	DismissedSince time.Time
	Limit          int
}

const unansweredSQL = `NOT EXISTS (SELECT FROM messages a
 WHERE a.thread_id=COALESCE(messages.thread_id,messages.id) AND a.seq>messages.seq
 AND a.kind='answer' AND a.author_session IS DISTINCT FROM messages.author_session AND a.retracted_at IS NULL
 AND (NOT messages.needs_decision OR (messages.to_session_id IS NULL AND cardinality(messages.mentions)=0)
 OR a.author_session=messages.to_session_id OR a.author_session::text=ANY(messages.mentions)))`

// openSQL selects the questions that still wait: the unanswered ones whose
// asker still waits, as it is not stopped and the question reached whom it
// asks in the last 24 hours, or waits for a holder of its scope. A question
// that needs a decision waits for a person until it is answered.
const openSQL = unansweredSQL + ` AND (messages.needs_decision OR ((COALESCE(messages.reached_at, messages.created_at) > now() - interval '24 hours'
 OR ` + unreachedSQL + `) AND NOT EXISTS (SELECT FROM sessions asker WHERE asker.id=messages.author_session AND asker.ended_at IS NOT NULL)))`

// askedSQL selects the messages of rooms r addressed to the session of the id.
func askedSQL(id string) string {
	return `(messages.to_session_id=` + id + ` OR ` + id + `::text=ANY(messages.mentions) OR ` + id + `=ANY(messages.scoped_to)
 OR (r.kind='direct' AND EXISTS (SELECT FROM memberships mb WHERE mb.room_id=r.id AND mb.session_id=` + id + `)))`
}

// InboxQuestions selects the open questions addressed to one owned session.
func (s *Store) InboxQuestions(ctx context.Context, f InboxFilter) ([]InboxQuestion, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+messageColumns+`, `+roomColumns+`, d.dismissed_at,
 `+stoppedUntil("NULLIF($3,'')::uuid", "messages.created_at")+`
 FROM messages JOIN rooms r ON r.id=messages.room_id
 LEFT JOIN inbox_dismissals d ON d.person=$1 AND d.message_id=messages.id
 WHERE messages.kind='question' AND messages.retracted_at IS NULL
 AND EXISTS (SELECT FROM sessions mine WHERE mine.person=$1 AND mine.state<>'ended' AND mine.last_seen_at>=$6 AND ($3='' OR mine.id::text=$3)
 AND messages.author_session IS DISTINCT FROM mine.id
 AND `+askedSQL("mine.id")+`)
 AND `+openSQL+`
 AND CASE WHEN $4 THEN d.dismissed_at >= $5 AND NOT messages.needs_decision
 ELSE d.dismissed_at IS NULL OR messages.needs_decision END
 ORDER BY messages.created_at DESC LIMIT $2`, f.Person, f.Limit, f.Session, f.Dismissed, f.DismissedSince, f.SeenSince)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (InboxQuestion, error) {
		var (
			m messageRow
			q InboxQuestion
		)
		err := row.Scan(append(append(m.fields(), roomFields(&q.Room)...), &q.DismissedAt, &q.StoppedUntil)...)
		q.Message = m.message()
		return q, err
	})
}

// HeldTurn is a turn held for review by the server's re-scan.
type HeldTurn struct {
	SessionID string
	TurnSeq   int64
	Rules     []string
	Findings  []api.ScanFinding
	HeldAt    time.Time
	Session   Session
}

// HeldTurns returns, newest first, up to limit turns of a person's
// sessions that the re-scan holds for review.
func (s *Store) HeldTurns(ctx context.Context, person string, limit int) ([]HeldTurn, error) {
	rows, err := s.pool.Query(ctx, `SELECT t.session_id, t.turn_seq, t.quarantine_rules, t.quarantine_findings, t.updated_at, `+sessionColumns+`
		FROM turns t JOIN sessions s ON s.id = t.session_id
		WHERE t.person = $1 AND t.scan_state = 'hit'
		ORDER BY t.updated_at DESC LIMIT $2`, person, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (HeldTurn, error) {
		var h HeldTurn
		err := row.Scan(append([]any{&h.SessionID, &h.TurnSeq, &h.Rules, &h.Findings, &h.HeldAt}, sessionFields(&h.Session)...)...)
		if len(h.Findings) == 0 {
			h.Findings = nil
		}
		h.Session.finish()
		return h, err
	})
}

// Dismiss takes a question out of a person's inbox.
func (s *Store) Dismiss(ctx context.Context, person, messageID string) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO inbox_dismissals (person, message_id) VALUES ($1, $2)
			ON CONFLICT DO NOTHING`, person, messageID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return s.inboxEvent(ctx, tx, person)
	})
}

// Restore puts a question the person dismissed back into their inbox.
func (s *Store) Restore(ctx context.Context, person, messageID string) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM inbox_dismissals WHERE person = $1 AND message_id = $2`, person, messageID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return s.inboxEvent(ctx, tx, person)
	})
}

// MarkDelivered records that a session of person got messages of a room by
// reading their thread: its deliveries of them are acknowledged, so that they
// are not delivered again, and a messages.read event tells the person's
// workstations which messages those were.
func (s *Store) MarkDelivered(ctx context.Context, person, sessionID, roomID string, ids []string) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `UPDATE deliveries SET acked_at = now()
			WHERE session_id = $1 AND acked_at IS NULL AND message_id = ANY($2::uuid[])
			RETURNING message_id::text`, sessionID, ids)
		if err != nil {
			return err
		}
		acked, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(acked) == 0 {
			return err
		}
		slices.Sort(acked)
		_, err = s.insertEvent(ctx, tx, api.Event{Type: api.EventMessagesRead, SessionID: sessionID, RoomID: roomID, MessageIDs: acked},
			eventRef{Person: person})
		return err
	})
}

// RecentMessages returns the newest limit messages of the rooms, newest
// first.
func (s *Store) RecentMessages(ctx context.Context, roomIDs []string, limit int) ([]Message, error) {
	return collectMessages(s.pool.Query(ctx, `SELECT `+messageColumns+` FROM messages
		WHERE room_id = ANY($1::uuid[]) AND retracted_at IS NULL ORDER BY seq DESC LIMIT $2`, roomIDs, limit))
}

// sessionRooms selects the ids of the rooms of the session s: those it is a
// member of, which its direct conversations are among, those of the
// repositories it worked in, and those of the tickets it holds, held or
// posted about.
const sessionRooms = `SELECT room_id FROM memberships WHERE session_id = s.id
	UNION SELECT id FROM rooms WHERE kind = 'repo' AND lower(key) IN (SELECT lower(u) FROM unnest(s.repos || s.repo) u)
	UNION SELECT id FROM rooms WHERE kind = 'task' AND key IN (
		SELECT scope_key FROM responsibilities WHERE session_id = s.id AND scope_kind = 'ticket'
		UNION ALL SELECT scope_key FROM past_responsibilities WHERE session_id = s.id AND scope_kind = 'ticket')
	UNION SELECT m.room_id FROM messages m JOIN rooms r ON r.id = m.room_id AND r.kind = 'task'
		WHERE m.author_session = s.id AND m.retracted_at IS NULL`

// JoinedRooms returns the ids of a person's rooms: those of a session of
// theirs (sessionRooms) that is open or ended since since, and those they
// wrote in as a person.
func (s *Store) JoinedRooms(ctx context.Context, person string, since time.Time) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT w.room_id FROM sessions s CROSS JOIN LATERAL (`+sessionRooms+`) w
			WHERE s.person = $1 AND (s.ended_at IS NULL OR s.ended_at >= $2)
		UNION SELECT room_id FROM messages
			WHERE author_person = $1 AND author_session IS NULL AND retracted_at IS NULL`, person, since)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	out := map[string]bool{}
	for _, id := range ids {
		out[id] = true
	}
	return out, err
}

// EndedSessions returns, most recently ended first, up to limit sessions
// that ended since since and are not private; with roomIDs set, only those
// that one of these rooms belongs to (sessionRooms). The caller filters by
// permission.
func (s *Store) EndedSessions(ctx context.Context, since time.Time, limit int, roomIDs []string) ([]Session, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+sessionColumns+sessionFrom+`
		WHERE s.ended_at >= $1 AND NOT s.private
			AND ($3::uuid[] IS NULL OR EXISTS (SELECT FROM (`+sessionRooms+`) w
				WHERE w.room_id = ANY($3::uuid[])))
		ORDER BY s.ended_at DESC LIMIT $2`, since, limit, roomIDs)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Session, error) { return scanSession(r) })
}

// ExchangeRow includes the room for the server's current permission check.
type ExchangeRow struct {
	Item api.Exchange
	Room Room
}

// Exchanges returns recent sends and deliveries, and the questions to the
// session, which has no delivery of those sent while it was stopped. Keep open
// questions first so ordinary chat cannot immediately push them out of the
// waiting list.
func (s *Store) Exchanges(ctx context.Context, id string) ([]ExchangeRow, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+messageColumns+`, `+roomColumns+`,
 COALESCE(peer.session_id::text,''), COALESCE(peer.handle,''),
 (messages.kind='question' AND `+openSQL+` AND
 (messages.author_session=$1 OR NOT EXISTS (SELECT FROM inbox_dismissals d JOIN sessions me ON me.person=d.person WHERE me.id=$1 AND d.message_id=messages.id))) AS waiting
 FROM (
   SELECT id FROM messages WHERE author_session=$1
   UNION SELECT message_id FROM deliveries WHERE session_id=$1
   UNION SELECT messages.id FROM messages JOIN rooms r ON r.id=messages.room_id
   WHERE messages.kind='question' AND `+askedSQL("$1::uuid")+`
 ) sent_or_received JOIN messages ON messages.id=sent_or_received.id
 JOIN rooms r ON r.id=messages.room_id
 LEFT JOIN session_handles peer ON peer.session_id=CASE
 WHEN messages.author_session=$1 THEN COALESCE(messages.to_session_id,
 (SELECT mb.session_id FROM memberships mb WHERE r.kind='direct' AND mb.room_id=r.id AND mb.session_id<>$1 LIMIT 1))
 ELSE messages.author_session END
 WHERE messages.retracted_at IS NULL
 ORDER BY waiting DESC,messages.seq DESC LIMIT 200`, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ExchangeRow, error) {
		var m messageRow
		var x ExchangeRow
		err := row.Scan(append(append(m.fields(), roomFields(&x.Room)...), &x.Item.PeerID, &x.Item.PeerHandle, &x.Item.Waiting)...)
		x.Item.Message = m.message().Message
		return x, err
	})
}
