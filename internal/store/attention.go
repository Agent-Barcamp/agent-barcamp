package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// What waits for a person: inboxes, read markers and the activity feed.
// The store selects candidates; the server applies the permission rule.

// inboxChanged tells the people whose inbox a new or deleted message
// changes: those a question asks (the other participants of a direct
// room, the owner of the session it is addressed to, the people and the
// owners of the sessions it mentions), and the author of an answer in a
// thread, whose answer settles the thread's questions.
func (s *Store) inboxChanged(ctx context.Context, tx pgx.Tx, room Room, msg Message) error {
	var people []string
	switch {
	case msg.Kind == api.KindQuestion:
		rows, err := tx.Query(ctx, `SELECT s.person FROM memberships m JOIN sessions s ON s.id = m.session_id
				WHERE $1 AND m.room_id = $2
			UNION SELECT direct_person FROM rooms WHERE $1 AND id = $2 AND direct_person <> ''
			UNION SELECT person FROM sessions WHERE id::text = ANY($3)
			UNION SELECT x FROM unnest($3::text[]) x WHERE NOT EXISTS (SELECT 1 FROM sessions WHERE id::text = x)`,
			room.Kind == api.RoomDirect, room.ID, append(nonNil(msg.Mentions), msg.ToSessionID))
		if err != nil {
			return err
		}
		if people, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return err
		}
	case msg.Kind == api.KindAnswer && msg.ThreadID != "":
		people = []string{msg.Author.Person}
	}
	for _, p := range people {
		if p == "" || (p == msg.Author.Person && msg.Kind == api.KindQuestion) {
			continue
		}
		if err := s.inboxEvent(ctx, tx, p); err != nil {
			return err
		}
	}
	return nil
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
}

// InboxQuestions returns, newest first, up to limit questions that ask
// person: in a direct room the person takes part in, addressed to one of
// their sessions, or mentioning them or one of their sessions; written by
// someone else, without an answer by the person or their sessions in the
// thread after it, and not dismissed by the person. The caller checks
// that the person may read each room.
func (s *Store) InboxQuestions(ctx context.Context, person string, limit int) ([]InboxQuestion, error) {
	rows, err := s.pool.Query(ctx, `WITH mine AS (SELECT id FROM sessions WHERE person = $1)
		SELECT `+messageColumns+`, `+roomColumns+` FROM messages
		JOIN rooms r ON r.id = messages.room_id
		WHERE messages.kind = 'question' AND messages.retracted_at IS NULL AND messages.author_person <> $1
			AND (
				(r.kind = 'direct' AND (r.direct_person = $1 OR EXISTS (SELECT 1 FROM memberships mb
					WHERE mb.room_id = r.id AND mb.session_id IN (SELECT id FROM mine))))
				OR messages.to_session_id IN (SELECT id FROM mine)
				OR messages.mentions && (ARRAY[$1] || ARRAY(SELECT id::text FROM mine)))
			AND NOT EXISTS (SELECT 1 FROM messages a
				WHERE a.thread_id = COALESCE(messages.thread_id, messages.id) AND a.seq > messages.seq
					AND a.kind = 'answer' AND a.author_person = $1 AND a.retracted_at IS NULL)
			AND NOT EXISTS (SELECT 1 FROM inbox_dismissals d WHERE d.person = $1 AND d.message_id = messages.id)
		ORDER BY messages.created_at DESC LIMIT $2`, person, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (InboxQuestion, error) {
		var (
			m    messageRow
			room Room
		)
		err := row.Scan(append(m.fields(), roomFields(&room)...)...)
		return InboxQuestion{Message: m.message(), Room: room}, err
	})
}

// HeldTurn is a turn held for review by the server's re-scan.
type HeldTurn struct {
	SessionID string
	TurnSeq   int64
	Rules     []string
	HeldAt    time.Time
	Session   Session
}

// HeldTurns returns, newest first, up to limit turns of a person's
// sessions that the re-scan holds for review.
func (s *Store) HeldTurns(ctx context.Context, person string, limit int) ([]HeldTurn, error) {
	rows, err := s.pool.Query(ctx, `SELECT t.session_id, t.turn_seq, t.quarantine_rules, t.updated_at, `+sessionColumns+`
		FROM turns t JOIN sessions s ON s.id = t.session_id
		WHERE t.person = $1 AND t.scan_state = 'hit'
		ORDER BY t.updated_at DESC LIMIT $2`, person, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (HeldTurn, error) {
		var h HeldTurn
		err := row.Scan(append([]any{&h.SessionID, &h.TurnSeq, &h.Rules, &h.HeldAt}, sessionFields(&h.Session)...)...)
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

// MarkRead moves a person's read marker of a room forward to seq.
func (s *Store) MarkRead(ctx context.Context, person, roomID string, seq int64) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO read_markers AS k (person, room_id, seq) VALUES ($1, $2, $3)
		ON CONFLICT (person, room_id) DO UPDATE SET seq = GREATEST(k.seq, excluded.seq), updated_at = now()`,
		person, roomID, seq)
	return err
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

// EndedSessions returns, most recently ended first, up to limit sessions
// that ended since since and are not private. The caller filters by
// permission.
func (s *Store) EndedSessions(ctx context.Context, since time.Time, limit int) ([]Session, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+sessionColumns+sessionFrom+`
		WHERE s.ended_at >= $1 AND NOT s.private ORDER BY s.ended_at DESC LIMIT $2`, since, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Session, error) { return scanSession(r) })
}
