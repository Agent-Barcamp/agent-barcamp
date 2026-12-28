package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// eventRef says whom an event concerns, which decides which workstations
// receive it.
type eventRef struct {
	RoomID    string
	SessionID string
	MessageID string
	// Person addresses the event to every workstation of a person only.
	Person string
	// Sessions adds the workstations of these sessions to those of the room.
	Sessions []string
}

// insertEvent appends an event and announces it. It takes the event lock, so
// it must be the last write of the transaction: the lock is held until
// commit and makes seq order equal commit order.
func (s *Store) insertEvent(ctx context.Context, tx pgx.Tx, ev api.Event, ref eventRef) (int64, error) {
	if _, err := tx.Exec(ctx, sqlXactLock, lockEvents); err != nil {
		return 0, err
	}
	ev.Seq = 0
	payload, err := json.Marshal(ev)
	if err != nil {
		return 0, err
	}
	var seq int64
	err = tx.QueryRow(ctx, `INSERT INTO events (type, room_id, session_id, message_id, person, payload, sessions)
		VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING seq`,
		string(ev.Type), nullable(ref.RoomID), nullable(ref.SessionID), nullable(ref.MessageID), nullable(ref.Person),
		payload, nonNil(ref.Sessions)).Scan(&seq)
	if err != nil {
		return 0, err
	}
	if s.pub != nil {
		if err := s.pub.Publish(ctx, tx, seq); err != nil {
			return 0, fmt.Errorf("publish event: %w", err)
		}
	}
	return seq, nil
}

// EventsFor returns up to limit events in (after, upTo] that concern the sessions
// of a workstation: events of rooms its open sessions joined, of messages
// that reached one of them through their scope, presence of
// sessions sharing a room with them, events of its own sessions, and events
// addressed to its person. Deliveries are filtered to the workstation's
// sessions.
func (s *Store) EventsFor(ctx context.Context, workstationID string, after, upTo int64, limit int) ([]api.Event, error) {
	rows, err := s.pool.Query(ctx, `SELECT e.seq, e.at, e.payload FROM events e
		WHERE e.seq > $2 AND e.seq <= $4 AND (
			EXISTS (SELECT 1 FROM memberships m JOIN sessions s ON s.id = m.session_id
				WHERE m.room_id = e.room_id AND s.workstation_id = $1 AND s.ended_at IS NULL)
			OR (e.sessions <> '{}' AND EXISTS (SELECT 1 FROM sessions s
				WHERE s.id = ANY(e.sessions) AND s.workstation_id = $1 AND s.ended_at IS NULL))
			OR (e.person IS NOT NULL AND EXISTS (SELECT 1 FROM workstations w
				WHERE w.id = $1 AND w.person = e.person))
			OR (e.room_id IS NULL AND e.person IS NULL AND e.session_id IS NOT NULL AND (
				EXISTS (SELECT 1 FROM sessions s WHERE s.id = e.session_id AND s.workstation_id = $1)
				OR EXISTS (SELECT 1 FROM memberships m1
					JOIN memberships m2 ON m2.room_id = m1.room_id
					JOIN sessions s ON s.id = m2.session_id
					WHERE m1.session_id = e.session_id AND s.workstation_id = $1 AND s.ended_at IS NULL)))
		)
		ORDER BY e.seq LIMIT $3`, workstationID, after, limit, upTo)
	if err != nil {
		return nil, err
	}
	events, err := pgx.CollectRows(rows, scanEvent)
	if err != nil {
		return nil, err
	}
	var seqs []int64
	for _, e := range events {
		if e.Type == api.EventMessageCreated {
			seqs = append(seqs, e.Seq)
		}
	}
	if len(seqs) == 0 {
		return events, nil
	}
	bySeq := map[int64][]api.Delivery{}
	rows, err = s.pool.Query(ctx, `SELECT d.event_seq, d.session_id, d.urgency, d.reason FROM deliveries d
		JOIN sessions s ON s.id = d.session_id
		WHERE d.event_seq = ANY($1) AND s.workstation_id = $2 ORDER BY d.session_id`, seqs, workstationID)
	if err != nil {
		return nil, err
	}
	var seq int64
	var d api.Delivery
	_, err = pgx.ForEachRow(rows, []any{&seq, &d.SessionID, &d.Urgency, &d.Reason}, func() error {
		bySeq[seq] = append(bySeq[seq], d)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i := range events {
		events[i].Deliveries = bySeq[events[i].Seq]
	}
	return events, nil
}

func scanEvent(row pgx.CollectableRow) (api.Event, error) {
	var (
		seq     int64
		at      time.Time
		payload []byte
	)
	if err := row.Scan(&seq, &at, &payload); err != nil {
		return api.Event{}, err
	}
	var ev api.Event
	if err := json.Unmarshal(payload, &ev); err != nil {
		return api.Event{}, err
	}
	ev.Seq, ev.At = seq, at
	return ev, nil
}

// UnackedWakes returns, as events, the messages up to seq maxSeq whose wake
// delivery to an open session of the workstation was not acknowledged. Each
// event lists only those deliveries. Events pruned after 24 hours are not
// re-sent.
func (s *Store) UnackedWakes(ctx context.Context, workstationID string, maxSeq int64) ([]api.Event, error) {
	rows, err := s.pool.Query(ctx, `SELECT e.seq, e.at, e.payload, d.session_id, d.reason FROM deliveries d
		JOIN sessions s ON s.id = d.session_id
		JOIN events e ON e.seq = d.event_seq
		WHERE s.workstation_id = $1 AND s.ended_at IS NULL AND d.acked_at IS NULL
			AND d.urgency = 'wake' AND e.seq <= $2
		ORDER BY e.seq, d.session_id`, workstationID, maxSeq)
	if err != nil {
		return nil, err
	}
	var out []api.Event
	var (
		seq       int64
		at        time.Time
		payload   []byte
		sessionID string
		reason    api.DeliveryReason
	)
	_, err = pgx.ForEachRow(rows, []any{&seq, &at, &payload, &sessionID, &reason}, func() error {
		d := api.Delivery{SessionID: sessionID, Urgency: api.UrgencyWake, Reason: reason}
		if n := len(out); n > 0 && out[n-1].Seq == seq {
			out[n-1].Deliveries = append(out[n-1].Deliveries, d)
			return nil
		}
		var ev api.Event
		if err := json.Unmarshal(payload, &ev); err != nil {
			return err
		}
		ev.Seq, ev.At, ev.Deliveries = seq, at, []api.Delivery{d}
		out = append(out, ev)
		return nil
	})
	return out, err
}

// MaxEventSeq returns the highest committed event seq.
func (s *Store) MaxEventSeq(ctx context.Context) (int64, error) {
	var seq int64
	err := s.pool.QueryRow(ctx, "SELECT COALESCE(max(seq), 0) FROM events").Scan(&seq)
	return seq, err
}

// CursorExpired reports whether events after seq were pruned or are older
// than maxAge, so a stream cannot resume from it.
func (s *Store) CursorExpired(ctx context.Context, after int64, maxAge time.Duration) (bool, error) {
	var expired bool
	err := s.pool.QueryRow(ctx, `SELECT $1 < (SELECT pruned_through FROM event_horizon)
		OR EXISTS (SELECT 1 FROM events WHERE seq > $1 AND at < now() - $2::interval)`,
		after, maxAge).Scan(&expired)
	return expired, err
}

// Ack records that a message reached a session.
func (s *Store) Ack(ctx context.Context, messageID, sessionID string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE deliveries SET acked_at = COALESCE(acked_at, now())
		WHERE message_id = $1 AND session_id = $2`, messageID, sessionID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
