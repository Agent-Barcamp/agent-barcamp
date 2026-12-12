package store

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// What waits for a person: inboxes, read markers and the activity feed.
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
		for _, p := range asked {
			if p != msg.Author.Person {
				people = append(people, p)
			}
		}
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
				if p != q.Author.Person && !slices.Contains(people, p) {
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

// askedPeople returns the people a question asks: the other participants
// of a direct room, the owner of the session it is addressed to, the
// people and the owners of the sessions it mentions.
func askedPeople(ctx context.Context, tx pgx.Tx, room Room, msg Message) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT s.person FROM memberships m JOIN sessions s ON s.id = m.session_id
			WHERE $1 AND m.room_id = $2
		UNION SELECT direct_person FROM rooms WHERE $1 AND id = $2 AND direct_person <> ''
		UNION SELECT person FROM sessions WHERE id::text = ANY($3)
		UNION SELECT x FROM unnest($3::text[]) x WHERE x <> '' AND NOT EXISTS (SELECT 1 FROM sessions WHERE id::text = x)`,
		room.Kind == api.RoomDirect, room.ID, append(nonNil(msg.Mentions), msg.ToSessionID))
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
	// AsksPerson is set when the question asks the person themselves: in
	// a direct room they take part in as a person, or by mentioning them.
	// Otherwise it asks one of their sessions.
	AsksPerson bool
	// DismissedAt is when the person dismissed the question, for
	// dismissed questions.
	DismissedAt *time.Time
}

// InboxFilter selects the questions of an inbox.
type InboxFilter struct {
	Person string
	// EscalateBefore lets in the questions that ask one of the person's
	// sessions and were asked before it; younger ones stay with the
	// sessions.
	EscalateBefore time.Time
	// Session, if set, lets in every question that asks this session of
	// the person, however young.
	Session string
	// Dismissed selects the questions the person dismissed since
	// DismissedSince instead of the open ones.
	Dismissed      bool
	DismissedSince time.Time
	Limit          int
}

// InboxQuestions returns, newest first, up to f.Limit questions that ask
// f.Person (InboxQuestion.AsksPerson), or one of their sessions: in a direct
// room the session takes part in, addressed to it or mentioning it. Those
// that ask only a session are left out while younger than
// f.EscalateBefore, unless they ask f.Session. Left out as well are
// questions the person wrote, questions with an answer in their thread
// after them by someone other than the asker, and (unless f.Dismissed
// selects them) questions the person dismissed. The caller checks that the
// person may read each room.
func (s *Store) InboxQuestions(ctx context.Context, f InboxFilter) ([]InboxQuestion, error) {
	var session *string
	if f.Session != "" {
		session = &f.Session
	}
	rows, err := s.pool.Query(ctx, `WITH mine AS (SELECT id FROM sessions WHERE person = $1)
		SELECT `+messageColumns+`, `+roomColumns+`,
			(r.kind = 'direct' AND r.direct_person = $1) OR messages.mentions && ARRAY[$1::text],
			d.dismissed_at
		FROM messages
		JOIN rooms r ON r.id = messages.room_id
		LEFT JOIN inbox_dismissals d ON d.person = $1 AND d.message_id = messages.id
		WHERE messages.kind = 'question' AND messages.retracted_at IS NULL AND messages.author_person <> $1
			AND ((r.kind = 'direct' AND r.direct_person = $1) OR messages.mentions && ARRAY[$1::text]
				OR (
					((r.kind = 'direct' AND EXISTS (SELECT 1 FROM memberships mb
							WHERE mb.room_id = r.id AND mb.session_id IN (SELECT id FROM mine)))
						OR messages.to_session_id IN (SELECT id FROM mine)
						OR messages.mentions && ARRAY(SELECT id::text FROM mine))
					AND (messages.created_at < $3
						OR ($4::uuid IS NOT NULL AND (messages.to_session_id = $4 OR messages.mentions && ARRAY[$4::text]
							OR (r.kind = 'direct' AND EXISTS (SELECT 1 FROM memberships mb
								WHERE mb.room_id = r.id AND mb.session_id = $4)))))))
			AND NOT EXISTS (SELECT 1 FROM messages a
				WHERE a.thread_id = COALESCE(messages.thread_id, messages.id) AND a.seq > messages.seq
					AND a.kind = 'answer' AND a.author_person <> messages.author_person AND a.retracted_at IS NULL)
			AND CASE WHEN $5 THEN d.dismissed_at >= $6 ELSE d.dismissed_at IS NULL END
		ORDER BY messages.created_at DESC LIMIT $2`,
		f.Person, f.Limit, f.EscalateBefore, session, f.Dismissed, f.DismissedSince)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (InboxQuestion, error) {
		var (
			m messageRow
			q InboxQuestion
		)
		err := row.Scan(append(append(m.fields(), roomFields(&q.Room)...), &q.AsksPerson, &q.DismissedAt)...)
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

// EscalateQuestions marks the questions asked before before, and not yet
// marked, as escalated: they now reach the inboxes of the people whose
// sessions they ask, who get inbox.changed. It returns how many people it
// told.
func (s *Store) EscalateQuestions(ctx context.Context, before time.Time) (int, error) {
	var people []string
	err := s.tx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `WITH escalated AS (
				UPDATE messages SET escalated_at = now()
				WHERE kind = 'question' AND escalated_at IS NULL AND retracted_at IS NULL AND created_at < $1
				RETURNING id, room_id, author_person, to_session_id, mentions)
			SELECT DISTINCT p.person FROM escalated e
			JOIN rooms r ON r.id = e.room_id
			CROSS JOIN LATERAL (
				SELECT s.person FROM sessions s WHERE s.id = e.to_session_id
				UNION SELECT s.person FROM sessions s WHERE s.id::text = ANY(e.mentions)
				UNION SELECT s.person FROM memberships m JOIN sessions s ON s.id = m.session_id
					WHERE r.kind = 'direct' AND m.room_id = r.id) p
			WHERE p.person <> e.author_person`, before)
		if err != nil {
			return err
		}
		if people, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return err
		}
		for _, p := range people {
			if err := s.inboxEvent(ctx, tx, p); err != nil {
				return err
			}
		}
		return nil
	})
	return len(people), err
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

// markReadSQL moves a person's read marker of a room forward.
const markReadSQL = `INSERT INTO read_markers AS k (person, room_id, seq) VALUES ($1, $2, $3)
	ON CONFLICT (person, room_id) DO UPDATE SET seq = GREATEST(k.seq, excluded.seq), updated_at = now()`

// MarkRead moves a person's read marker of a room forward to seq.
func (s *Store) MarkRead(ctx context.Context, person, roomID string, seq int64) error {
	_, err := s.pool.Exec(ctx, markReadSQL, person, roomID, seq)
	return err
}

// MarkReadBySession records that a session of person read a room's
// messages up to seq through its history: the person's read marker moves
// forward, the session's deliveries of those messages count as
// acknowledged, so that they are not delivered again, and a messages.read
// event tells the person's workstations which messages that were.
func (s *Store) MarkReadBySession(ctx context.Context, person, sessionID, roomID string, seq int64) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, markReadSQL, person, roomID, seq); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `UPDATE deliveries d SET acked_at = now()
			FROM messages m
			WHERE d.session_id = $1 AND d.acked_at IS NULL AND m.id = d.message_id AND m.room_id = $2 AND m.seq <= $3
			RETURNING d.message_id::text`, sessionID, roomID, seq)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(ids) == 0 {
			return err
		}
		slices.Sort(ids)
		_, err = s.insertEvent(ctx, tx, api.Event{Type: api.EventMessagesRead, SessionID: sessionID, RoomID: roomID, MessageIDs: ids},
			eventRef{Person: person})
		return err
	})
}

// RoomActivity is what a person has not read in a room, and when the
// room's newest message was written.
type RoomActivity struct {
	Unread        int
	LastMessageAt *time.Time
}

// RoomActivities returns per room the messages others than person wrote
// after the person's read marker, up to api.MaxUnread, and the time of the
// newest message.
func (s *Store) RoomActivities(ctx context.Context, person string, roomIDs []string) (map[string]RoomActivity, error) {
	rows, err := s.pool.Query(ctx, `SELECT r.id,
			(SELECT count(*) FROM (SELECT 1 FROM messages m WHERE m.room_id = r.id AND m.retracted_at IS NULL
				AND m.author_person <> $1 AND m.seq > COALESCE(k.seq, 0) LIMIT $3) u),
			(SELECT m.created_at FROM messages m WHERE m.room_id = r.id AND m.retracted_at IS NULL
				ORDER BY m.seq DESC LIMIT 1)
		FROM unnest($2::uuid[]) AS r(id)
		LEFT JOIN read_markers k ON k.person = $1 AND k.room_id = r.id`, person, roomIDs, api.MaxUnread)
	if err != nil {
		return nil, err
	}
	out := map[string]RoomActivity{}
	var (
		id string
		a  RoomActivity
	)
	_, err = pgx.ForEachRow(rows, []any{&id, &a.Unread, &a.LastMessageAt}, func() error {
		out[id] = a
		return nil
	})
	return out, err
}

// RecentMessages returns the newest limit messages of the rooms, newest
// first.
func (s *Store) RecentMessages(ctx context.Context, roomIDs []string, limit int) ([]Message, error) {
	return collectMessages(s.pool.Query(ctx, `SELECT `+messageColumns+` FROM messages
		WHERE room_id = ANY($1::uuid[]) AND retracted_at IS NULL ORDER BY seq DESC LIMIT $2`, roomIDs, limit))
}

// JoinedRooms returns the ids of a person's rooms: those a session of theirs
// is a member of and that is open or ended since since, and those they
// wrote in as a person.
func (s *Store) JoinedRooms(ctx context.Context, person string, since time.Time) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT m.room_id FROM memberships m JOIN sessions s ON s.id = m.session_id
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

// RecentWarnings returns, newest first, up to limit warnings of the rooms
// written since since.
func (s *Store) RecentWarnings(ctx context.Context, roomIDs []string, since time.Time, limit int) ([]Message, error) {
	return collectMessages(s.pool.Query(ctx, `SELECT `+messageColumns+` FROM messages
		WHERE room_id = ANY($1::uuid[]) AND kind = 'warning' AND retracted_at IS NULL AND created_at >= $2
		ORDER BY seq DESC LIMIT $3`, roomIDs, since, limit))
}

// EndedSessions returns, most recently ended first, up to limit sessions
// that ended since since and are not private; with roomIDs set, only those
// that were members of one of these rooms. The caller filters by
// permission.
func (s *Store) EndedSessions(ctx context.Context, since time.Time, limit int, roomIDs []string) ([]Session, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+sessionColumns+sessionFrom+`
		WHERE s.ended_at >= $1 AND NOT s.private
			AND ($3::uuid[] IS NULL OR EXISTS (SELECT 1 FROM memberships m
				WHERE m.session_id = s.id AND m.room_id = ANY($3::uuid[])))
		ORDER BY s.ended_at DESC LIMIT $2`, since, limit, roomIDs)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Session, error) { return scanSession(r) })
}
