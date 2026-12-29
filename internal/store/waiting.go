package store

import (
	"context"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// What a session is given for coming to hold a scope: the questions that
// wait for a holder, and the pins it was not told of.

// unreachedSQL selects the questions that wait for a holder: nobody was
// reached, or those reached have stopped.
const unreachedSQL = `messages.scope_waits AND NOT EXISTS (SELECT FROM sessions holder
 WHERE holder.id = ANY(messages.scoped_to) AND holder.ended_at IS NULL)`

// waitingSQL selects the questions to hand to a holder: unreached ones that
// are unanswered and whose asker still runs.
const waitingSQL = unreachedSQL + ` AND messages.retracted_at IS NULL AND messages.expires_at > now() AND ` +
	unansweredSQL + ` AND EXISTS (SELECT FROM sessions asker
 WHERE asker.id = messages.author_session AND asker.ended_at IS NULL)`

// WaitingQuestions returns, oldest first, the questions that wait for a
// holder of one of the scopes, or of what they cover.
//
// It needs no lock against a question being posted: the caller has committed
// what the session holds, and the poster looks for holders again once its
// question is committed, so whichever comes later sees the other.
func (s *Store) WaitingQuestions(ctx context.Context, scopes []api.Scope) ([]RoomMessage, error) {
	kinds, repos, keys, prefixes, every := scopeArrays(scopes, true)
	return collectRoomMessages(s.pool.Query(ctx, `SELECT `+messageColumns+`, `+roomColumns+`
		FROM messages JOIN rooms r ON r.id = messages.room_id
		WHERE `+waitingSQL+` AND `+scopeMatch("messages", "messages", "scope_waits AND retracted_at IS NULL")+`
		ORDER BY messages.seq LIMIT $1`, candidateLimit, kinds, repos, keys, prefixes, every))
}

// HandOut gives a waiting question to the session of the delivery, and
// reports whether it did. Of concurrent calls for a question, one does.
func (s *Store) HandOut(ctx context.Context, messageID string, d api.Delivery) (bool, error) {
	var done bool
	err := s.tx(ctx, func(tx pgx.Tx) error {
		done = false
		// the others wait here, and then see that it is taken
		if _, err := tx.Exec(ctx, `SELECT FROM messages WHERE id = $1 FOR UPDATE`, messageID); err != nil {
			return err
		}
		var r messageRow
		err := tx.QueryRow(ctx, `SELECT `+messageColumns+` FROM messages WHERE messages.id = $1 AND `+waitingSQL,
			messageID).Scan(r.fields()...)
		if err != nil {
			if notFound(err) == ErrNotFound {
				return nil
			}
			return err
		}
		msg := r.message()
		room, err := scanRoom(tx.QueryRow(ctx, `SELECT `+roomColumns+` FROM rooms r WHERE r.id = $1`, msg.RoomID))
		if err != nil {
			return err
		}
		stopped := msg.ScopedTo
		msg.ScopedTo, done = []string{d.SessionID}, true
		if _, err := tx.Exec(ctx, `UPDATE messages SET scoped_to = $2, reached_at = now() WHERE id = $1`,
			messageID, msg.ScopedTo); err != nil {
			return err
		}
		// a stopped one that comes back no longer has it
		if _, err := tx.Exec(ctx, `DELETE FROM deliveries WHERE message_id = $1 AND session_id = ANY($2::uuid[])`,
			messageID, nonNil(stopped)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO scope_seen (session_id, item_id) VALUES ($1, $2)
			ON CONFLICT DO NOTHING`, d.SessionID, messageID); err != nil {
			return err
		}
		if err := s.deliverLater(ctx, tx, msg, d); err != nil {
			return err
		}
		// those it no longer asks hear of it too
		was := msg
		was.ScopedTo = slices.Concat(stopped, msg.ScopedTo)
		return s.inboxChanged(ctx, tx, room, was)
	})
	return done, err
}

// TellPin delivers a pinned message to a session, unless the session got it
// or was told of it before.
func (s *Store) TellPin(ctx context.Context, msg Message, d api.Delivery) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		// a deletion waits for this, then finds what was delivered
		tag, err := tx.Exec(ctx, `SELECT FROM messages WHERE id = $1 AND retracted_at IS NULL FOR SHARE`, msg.ID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		tag, err = tx.Exec(ctx, `INSERT INTO scope_seen (session_id, item_id)
			SELECT $1::uuid, $2::uuid WHERE NOT EXISTS (SELECT FROM deliveries WHERE session_id = $1 AND message_id = $2)
			ON CONFLICT DO NOTHING`, d.SessionID, msg.ID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return s.deliverLater(ctx, tx, msg, d)
	})
}

// deliverLater delivers a message posted earlier, with an event that only
// the workstation of the reached session gets.
func (s *Store) deliverLater(ctx context.Context, tx pgx.Tx, msg Message, d api.Delivery) error {
	seq, err := s.insertEvent(ctx, tx, api.Event{Type: api.EventMessageCreated, Message: &msg.Message, RoomID: msg.RoomID},
		eventRef{MessageID: msg.ID, Sessions: []string{d.SessionID}})
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO deliveries (message_id, session_id, urgency, event_seq, reason)
		VALUES ($1, $2, $3, $4, $5)`, msg.ID, d.SessionID, string(d.Urgency), seq, string(d.Reason))
	return err
}
