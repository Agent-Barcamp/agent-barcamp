package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// ErrTurnChanged reports that a turn changed since it was read.
var ErrTurnChanged = errors.New("turn changed since it was read")

// Retraction is a queued job that redacts a deleted message from the turns
// of the sessions it reached. It holds no text: the job reads the text
// from the hidden message row, which it deletes when done.
//
// The ordering that keeps the text out of every other place:
//
//  1. DeleteMessage hides the row (retracted_at), deletes the deliveries,
//     the message.created event and the idempotency key, writes the
//     tombstone, queues the job with the sessions and delivery times, and
//     emits message.retracted, in one transaction.
//  2. A replica claims the job, reads the text into memory, redacts each
//     turn in its own transaction (RedactTurn), and forgets the text.
//  3. FinishRetraction hard-deletes the row and the job in one
//     transaction. A crash before it leaves both, and the job runs again;
//     turns already redacted no longer contain the text.
type Retraction struct {
	MessageID string
	// Sessions and Delivered are the sessions the message reached and
	// when, pairwise.
	Sessions  []string
	Delivered []time.Time
	// Attempts counts the claims, this one included.
	Attempts int
}

// ClaimRetraction leases the oldest due retraction job so that one replica
// runs it. It returns false when none is due.
func (s *Store) ClaimRetraction(ctx context.Context, lease time.Duration) (Retraction, bool, error) {
	var r Retraction
	err := s.pool.QueryRow(ctx, `UPDATE retractions SET not_before = now() + $1::interval, attempts = attempts + 1
		WHERE message_id = (SELECT message_id FROM retractions WHERE not_before <= now()
			ORDER BY not_before LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING message_id, sessions, delivered, attempts`, lease).Scan(&r.MessageID, &r.Sessions, &r.Delivered, &r.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return Retraction{}, false, nil
	}
	return r, err == nil, err
}

// RetractedTexts returns the texts its author wrote of a deleted message
// whose row waits for its retraction job, its body and subject, or
// ErrNotFound once the row is gone. The caller keeps them in memory only.
func (s *Store) RetractedTexts(ctx context.Context, messageID string) ([]string, error) {
	var body, subject string
	err := s.pool.QueryRow(ctx, `SELECT body, subject FROM messages WHERE id = $1 AND retracted_at IS NOT NULL`,
		messageID).Scan(&body, &subject)
	return []string{body, subject}, notFound(err)
}

// RetractedMessages returns, for those of the ids that are deleted
// messages, their texts (RetractedTexts) while their row waits for its
// retraction job and none after. The caller keeps the texts in memory only.
func (s *Store) RetractedMessages(ctx context.Context, ids []string) (map[string][]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT t.id::text, COALESCE(m.body, ''), COALESCE(m.subject, '') FROM tombstones t
		LEFT JOIN messages m ON m.id = t.id AND m.retracted_at IS NOT NULL
		WHERE t.item_type = 'message' AND t.id = ANY($1::uuid[])`, ids)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	var id, body, subject string
	_, err = pgx.ForEachRow(rows, []any{&id, &body, &subject}, func() error {
		out[id] = []string{body, subject}
		return nil
	})
	return out, err
}

// RetractionTurns returns the turns of the job's sessions that were
// uploaded (created or appended to) at or after the message reached them.
func (s *Store) RetractionTurns(ctx context.Context, r Retraction) ([]Turn, error) {
	return collectTurns(s.pool.Query(ctx, `SELECT `+turnColumns+` FROM turns t
		JOIN unnest($1::uuid[], $2::timestamptz[]) AS d(session_id, delivered)
			ON t.session_id = d.session_id AND t.updated_at >= d.delivered
		ORDER BY t.session_id, t.turn_seq`, r.Sessions, r.Delivered))
}

// RedactTurn replaces the entries of a turn as read with redacted ones,
// rewrites its search chunks, deletes its session's summary (made from the
// old text), and emits turn.redacted for messageID to the owner. A turn
// uploaded or redacted since it was read fails with ErrTurnChanged, and a
// deleted one with ErrNotFound. A body in object storage is written under
// a new key; the old key is queued for deletion and returned.
func (s *Store) RedactTurn(ctx context.Context, read Turn, entries []api.TranscriptEntry, messageID string,
	bodies Bodies) (string, error) {
	data, err := json.Marshal(entries)
	if err != nil {
		return "", err
	}
	var oldKey string
	err = s.tx(ctx, func(tx pgx.Tx) error {
		var updatedAt time.Time
		var key *string
		if err := tx.QueryRow(ctx, `SELECT updated_at, body_key FROM turns
			WHERE session_id = $1 AND turn_seq = $2 AND created_at = $3 FOR UPDATE`,
			read.SessionID, read.TurnSeq, read.CreatedAt).Scan(&updatedAt, &key); err != nil {
			return notFound(err)
		}
		if !updatedAt.Equal(read.UpdatedAt) {
			return ErrTurnChanged
		}
		newKey, inline, err := saveBody(ctx, bodies, read.CreatedAt, read.SessionID, read.TurnSeq, data)
		if err != nil {
			return err
		}
		// A changed updated_at makes a scan claimed before finish without
		// effect; the cleared lease lets the turn be scanned again at once.
		if _, err := tx.Exec(ctx, `UPDATE turns SET updated_at = now(), body = $4, body_key = $5, body_size = $6,
				index_text = '', chunked = true, scan_lease = NULL
			WHERE session_id = $1 AND turn_seq = $2 AND created_at = $3`,
			read.SessionID, read.TurnSeq, read.CreatedAt, inline, nullable(newKey), len(data)); err != nil {
			return err
		}
		attrs, err := sessionAttributes(ctx, tx, read.SessionID)
		if err != nil {
			return err
		}
		c := chunkContext{repos: read.Repos, attributes: attrs}
		if err := writeChunks(ctx, tx, read.SessionID, read.TurnSeq, read.CreatedAt, c, entries); err != nil {
			return err
		}
		if err := adoptObject(ctx, tx, newKey); err != nil {
			return err
		}
		if oldKey = deref(key); oldKey != "" {
			if err := queueObjectDeletions(ctx, tx, []string{oldKey}); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM summaries WHERE session_id = $1`, read.SessionID); err != nil {
			return err
		}
		_, err = s.insertEvent(ctx, tx, api.Event{Type: api.EventTurnRedacted, SessionID: read.SessionID,
			TurnSeq: read.TurnSeq, MessageID: messageID}, eventRef{SessionID: read.SessionID, Person: read.Owner.Person})
		return err
	})
	if err != nil {
		return "", err
	}
	return oldKey, nil
}

// FinishRetraction hard-deletes the hidden message row and the job.
func (s *Store) FinishRetraction(ctx context.Context, messageID string) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM messages WHERE id = $1 AND retracted_at IS NOT NULL`, messageID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM retractions WHERE message_id = $1`, messageID)
		return err
	})
}

// RetryRetraction records a failed run of a job and makes it due again
// after backoff.
func (s *Store) RetryRetraction(ctx context.Context, messageID string, backoff time.Duration, cause error) error {
	_, err := s.pool.Exec(ctx, `UPDATE retractions SET not_before = now() + $2::interval, last_error = $3
		WHERE message_id = $1`, messageID, backoff, cause.Error())
	return err
}
