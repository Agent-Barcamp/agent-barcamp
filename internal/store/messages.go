package store

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/textsearch"
)

// NewMessage is a message to post.
type NewMessage struct {
	RoomID  string
	Author  api.Principal
	Kind    api.MessageKind
	Body    string
	Subject string
	// NeedsDecision marks a question that needs the asked person's decision.
	NeedsDecision bool
	ThreadID      string
	Mentions      []string
	ToSessionID   string
	ExpiresAt     time.Time
	// IdempotencyKey, if set, makes a repeated post by the same person
	// within 24 hours return the first message.
	IdempotencyKey string
	// Scope is what the message is about. Pin pins it to the scope, and
	// PinTracked ends the pin with the scope's subject.
	Scope           *api.Scope
	Pin, PinTracked bool
	// Resolve, with Scope, decides whom the scope reaches, among the
	// responsibilities covering it as the transaction of the post sees them.
	Resolve func(list []Responsibility, members []Session) ([]api.Delivery, error)
	// Also are sessions that the delivery rules consider besides the room's
	// members, such as those it mentions that did not join.
	Also []string
}

// Message is a stored message.
type Message struct {
	api.Message
	ToSessionID string
	// ScopedTo are the sessions a question's scope reached.
	ScopedTo []string
	// Waits is set for a question that reached no running session when it
	// was posted.
	Waits bool
}

// messageColumns select a message of the table messages, with the
// attributes of its author's session, which name it, the number of replies
// in its thread, the scope of the message that started its thread and
// whether it is between two sessions.
const messageColumns = `messages.id, messages.seq, messages.room_id, messages.author_person, messages.author_display,
	messages.author_session, messages.kind, messages.body, messages.subject, messages.needs_decision, messages.thread_id, messages.mentions,
	messages.to_session_id, messages.created_at, messages.expires_at,
	COALESCE((SELECT handle FROM session_handles WHERE session_id = messages.author_session), ''),
 (SELECT s.attributes FROM sessions s WHERE s.id = messages.author_session),
 ARRAY(SELECT h.handle FROM unnest(messages.mentions) WITH ORDINALITY AS mention(value,ord)
 JOIN session_handles h ON h.session_id=CASE WHEN mention.value ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$' THEN mention.value::uuid END
 ORDER BY mention.ord),
	(SELECT count(*) FROM messages r WHERE r.thread_id = messages.id AND r.retracted_at IS NULL),
	messages.scope_kind, messages.scope_repo, messages.scope_key, messages.scoped_to, messages.scope_waits,
	CASE WHEN messages.thread_id IS NOT NULL THEN (SELECT ARRAY[root.scope_kind, root.scope_repo, root.scope_key]
		FROM messages root WHERE root.id = messages.thread_id AND root.retracted_at IS NULL) END,
	EXISTS (SELECT FROM rooms d WHERE d.id = messages.room_id AND d.kind = 'direct')`

// messageRow holds the scan targets of messageColumns.
type messageRow struct {
	m                         Message
	authorSession, thread, to *string
	attrs                     []api.Attribute
	scope                     [3]*string
	rootScope                 []*string
}

func (r *messageRow) fields() []any {
	m := &r.m
	return []any{&m.ID, &m.Seq, &m.RoomID, &m.Author.Person, &m.Author.DisplayName, &r.authorSession,
		&m.Kind, &m.Body, &m.Subject, &m.NeedsDecision, &r.thread, &m.Mentions, &r.to, &m.CreatedAt, &m.ExpiresAt, &m.Author.SessionHandle, &r.attrs, &m.MentionHandles, &m.Replies,
		&r.scope[0], &r.scope[1], &r.scope[2], &m.ScopedTo, &m.Waits,
		&r.rootScope, &m.Direct}
}

// message completes the scanned message.
func (r *messageRow) message() Message {
	m := r.m
	m.Author.SessionID, m.ThreadID, m.ToSessionID = deref(r.authorSession), deref(r.thread), deref(r.to)
	// Messages reach every reader of their room, so only attributes
	// visible to readers name the author's session.
	attrs := api.ReaderAttributes(r.attrs)
	m.Author.SessionName, m.Author.Ticket = api.SessionName(attrs, m.Author.SessionID), api.Ticket(attrs)
	if len(m.MentionHandles) == 0 {
		m.MentionHandles = nil
	}
	if len(m.Mentions) == 0 {
		m.Mentions = nil
	}
	m.Scope = scanScope(r.scope[:])
	if m.About = m.Scope; m.About == nil && r.rootScope != nil {
		m.About = scanScope(r.rootScope)
	}
	if len(m.ScopedTo) == 0 {
		m.ScopedTo = nil
	}
	return m
}

// scanScope is the scope of the three scope columns, nil for none.
func scanScope(c []*string) *api.Scope {
	kind := deref(c[0])
	if kind == "" {
		return nil
	}
	return &api.Scope{Kind: api.ScopeKind(kind), Repo: deref(c[1]), Key: deref(c[2])}
}

func scanMessage(row pgx.Row) (Message, error) {
	var r messageRow
	if err := row.Scan(r.fields()...); err != nil {
		return Message{}, notFound(err)
	}
	return r.message(), nil
}

// DeliveryFunc decides which of a room's member sessions, and of the others
// a message is for, get it pushed, and how urgently.
type DeliveryFunc func(room Room, members []Session, msg Message) []api.Delivery

// PostMessage stores a message, its deliveries and its message.created
// event in one transaction. It returns the existing message and true when
// the idempotency key was used before.
func (s *Store) PostMessage(ctx context.Context, n NewMessage, deliver DeliveryFunc) (Message, bool, error) {
	var (
		out      Message
		existing string
	)
	err := s.tx(ctx, func(tx pgx.Tx) error {
		var id string
		if n.IdempotencyKey != "" {
			err := tx.QueryRow(ctx, `INSERT INTO idempotency_keys AS k (person, key, message_id)
				VALUES ($1, $2, gen_random_uuid())
				ON CONFLICT (person, key) DO UPDATE SET message_id = gen_random_uuid(), created_at = now()
					WHERE k.created_at < now() - interval '24 hours'
				RETURNING message_id`, n.Author.Person, n.IdempotencyKey).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				return tx.QueryRow(ctx, `SELECT message_id FROM idempotency_keys WHERE person = $1 AND key = $2`,
					n.Author.Person, n.IdempotencyKey).Scan(&existing)
			}
			if err != nil {
				return err
			}
		} else if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()`).Scan(&id); err != nil {
			return err
		}

		room, err := scanRoom(tx.QueryRow(ctx, `UPDATE rooms r SET last_post_at = now()
			WHERE r.id = $1 AND r.closed_at IS NULL RETURNING `+roomColumns, n.RoomID))
		if errors.Is(err, ErrNotFound) {
			if _, err := scanRoom(tx.QueryRow(ctx, `SELECT `+roomColumns+` FROM rooms r WHERE r.id = $1`, n.RoomID)); err != nil {
				return err
			}
			return ErrRoomClosed
		}
		if err != nil {
			return err
		}

		var scope [3]any
		if sc := n.Scope; sc != nil {
			scope = [3]any{string(sc.Kind), sc.Repo, sc.Key}
		}
		out, err = scanMessage(tx.QueryRow(ctx, `INSERT INTO messages
			(id, room_id, author_person, author_display, author_session, kind, body, thread_id, mentions,
			 to_session_id, created_at, expires_at, terms_tsv, subject, needs_decision,
			 scope_kind, scope_repo, scope_key, pinned, pin_tracked)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, now(), $11, to_tsvector('simple', $12), $13, $14,
			 $15, $16, $17, $18, $19)
			RETURNING `+messageColumns,
			id, n.RoomID, n.Author.Person, n.Author.DisplayName, nullable(n.Author.SessionID), string(n.Kind),
			n.Body, nullable(n.ThreadID), nonNil(n.Mentions), nullable(n.ToSessionID), n.ExpiresAt,
			searchTerms(n.Subject, n.Body), n.Subject, n.NeedsDecision, scope[0], scope[1], scope[2], n.Pin, n.PinTracked))
		if err != nil {
			return err
		}
		members, err := roomMembers(ctx, tx, n.RoomID, time.Time{})
		if err != nil {
			return err
		}
		others, err := collectSessions(tx.Query(ctx, `SELECT `+sessionColumns+sessionFrom+`
			WHERE s.id = ANY($1::uuid[]) AND s.ended_at IS NULL
				AND NOT EXISTS (SELECT FROM memberships m WHERE m.room_id = $2 AND m.session_id = s.id)`,
			nonNil(n.Also), n.RoomID))
		if err != nil {
			return err
		}
		deliveries := deliver(room, append(slices.Clip(members), others...), out)
		// the sessions the scope reaches need not be members of the room
		var scoped []string
		if n.Scope != nil && n.Resolve != nil {
			list, err := scopedResponsibilities(ctx, tx, []api.Scope{*n.Scope})
			if err != nil {
				return err
			}
			reached, err := n.Resolve(list, members)
			if err != nil {
				return err
			}
			for _, d := range reached {
				scoped = append(scoped, d.SessionID)
				deliveries = addDelivery(deliveries, d)
			}
		}
		if len(scoped) > 0 {
			// what reached a session is not told again when it touches the scope
			if _, err := tx.Exec(ctx, `INSERT INTO scope_seen (session_id, item_id)
				SELECT i, $2 FROM unnest($1::uuid[]) i ON CONFLICT DO NOTHING`, scoped, id); err != nil {
				return err
			}
			if n.Kind == api.KindQuestion {
				if _, err := tx.Exec(ctx, `UPDATE messages SET scoped_to = $2 WHERE id = $1`, id, scoped); err != nil {
					return err
				}
				out.ScopedTo = scoped
			}
		}
		if n.Kind == api.KindQuestion && n.Scope != nil && n.Resolve != nil && len(scoped) == 0 {
			// it waits unless a mention took it to a running session
			if err := tx.QueryRow(ctx, `UPDATE messages SET scope_waits = NOT EXISTS (SELECT FROM sessions
				WHERE id::text = ANY(mentions) AND id IS DISTINCT FROM author_session AND ended_at IS NULL)
				WHERE id = $1 RETURNING scope_waits`, id).Scan(&out.Waits); err != nil {
				return err
			}
		}
		// whom it reaches gets the event, member of the room or not
		reached := make([]string, len(deliveries))
		for i, d := range deliveries {
			reached[i] = d.SessionID
		}
		seq, err := s.insertEvent(ctx, tx, api.Event{Type: api.EventMessageCreated, Message: &out.Message, RoomID: n.RoomID},
			eventRef{RoomID: n.RoomID, MessageID: id, Sessions: reached})
		if err != nil {
			return err
		}
		for _, d := range deliveries {
			if _, err := tx.Exec(ctx, `INSERT INTO deliveries (message_id, session_id, urgency, event_seq, reason)
				VALUES ($1, $2, $3, $4, $5)`, id, d.SessionID, string(d.Urgency), seq, string(d.Reason)); err != nil {
				return err
			}
		}
		return s.inboxChanged(ctx, tx, room, out)
	})
	if err != nil {
		return Message{}, false, err
	}
	if existing != "" {
		m, err := s.GetMessage(ctx, existing)
		return m, true, err
	}
	return out, false, nil
}

// searchTerms is what a message's terms_tsv indexes besides its body: the
// identifiers of both expanded, and the subject's own words, which body_tsv
// does not hold.
func searchTerms(subject, body string) string {
	if subject == "" {
		return textsearch.Terms(body)
	}
	return subject + " " + textsearch.Terms(subject+"\n"+body)
}

// DecisionPending reports whether a question that needs a decision has no
// answer from an asked session yet.
func (s *Store) DecisionPending(ctx context.Context, id string) (bool, error) {
	var pending bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM messages WHERE messages.id = $1 AND messages.needs_decision
		AND messages.retracted_at IS NULL AND `+unansweredSQL+`)`, id).Scan(&pending)
	return pending, err
}

// addDelivery adds a delivery to the list, keeping one per session: a
// mention or another delivery to the session itself stays the reason, and
// the stronger urgency wins.
func addDelivery(list []api.Delivery, d api.Delivery) []api.Delivery {
	for i, have := range list {
		if have.SessionID == d.SessionID {
			if d.Urgency == api.UrgencyWake {
				list[i].Urgency = d.Urgency
			}
			return list
		}
	}
	return append(list, d)
}

// PostRetryAfter returns how long a session must wait before it may post
// again when it posted limit messages within window already, and 0 when it
// may post now.
func (s *Store) PostRetryAfter(ctx context.Context, sessionID string, limit int, window time.Duration) (time.Duration, error) {
	var wait *time.Duration
	err := s.pool.QueryRow(ctx, `SELECT created_at + $3::interval - now() FROM messages
		WHERE author_session = $1 AND created_at > now() - $3::interval
		ORDER BY created_at DESC OFFSET $2 - 1 LIMIT 1`, sessionID, limit, window.String()).Scan(&wait)
	if errors.Is(err, pgx.ErrNoRows) || wait == nil {
		return 0, nil
	}
	return max(*wait, time.Second), err
}

// GetMessage returns a message.
func (s *Store) GetMessage(ctx context.Context, id string) (Message, error) {
	return scanMessage(s.pool.QueryRow(ctx, `SELECT `+messageColumns+` FROM messages
		WHERE id = $1 AND retracted_at IS NULL`, id))
}

// ListMessages returns up to limit messages of a room, newest first, with a
// seq below before (0 for the newest) and above after.
func (s *Store) ListMessages(ctx context.Context, roomID string, before, after int64, limit int) ([]Message, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+messageColumns+` FROM messages
		WHERE room_id = $1 AND retracted_at IS NULL AND ($2 = 0 OR seq < $2) AND seq > $4 ORDER BY seq DESC LIMIT $3`,
		roomID, before, limit, after)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Message, error) { return scanMessage(r) })
}

// DeleteMessage deletes a message: its deliveries, its message.created
// event and its idempotency key go, a tombstone records who deleted it, and
// a message.retracted event tells every subscriber. A message that reached
// no session goes at once. One that reached sessions is hidden from every
// read and queued for retraction from their transcripts; the retraction job
// reads its text from the row and then hard-deletes it (see Retraction).
func (s *Store) DeleteMessage(ctx context.Context, id, deletedBy string) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		msg, err := scanMessage(tx.QueryRow(ctx, `UPDATE messages SET retracted_at = now() WHERE id = $1 AND retracted_at IS NULL
			RETURNING `+messageColumns, id))
		if err != nil {
			return err
		}
		roomID, owner := msg.RoomID, msg.Author.Person
		var (
			sessions  []string
			delivered []time.Time
		)
		rows, err := tx.Query(ctx, `DELETE FROM deliveries WHERE message_id = $1 RETURNING session_id, created_at`, id)
		if err != nil {
			return err
		}
		var (
			session string
			at      time.Time
		)
		if _, err := pgx.ForEachRow(rows, []any{&session, &at}, func() error {
			sessions, delivered = append(sessions, session), append(delivered, at)
			return nil
		}); err != nil {
			return err
		}
		// sessions told of it when they touched its scope got it too
		rows, err = tx.Query(ctx, `DELETE FROM scope_seen WHERE item_id = $1 RETURNING session_id, seen_at`, id)
		if err != nil {
			return err
		}
		if _, err := pgx.ForEachRow(rows, []any{&session, &at}, func() error {
			if i := slices.Index(sessions, session); i < 0 {
				sessions, delivered = append(sessions, session), append(delivered, at)
			} else if at.Before(delivered[i]) {
				delivered[i] = at
			}
			return nil
		}); err != nil {
			return err
		}
		queries := []string{
			`DELETE FROM events WHERE message_id = $1 AND type = 'message.created'`,
			`DELETE FROM idempotency_keys WHERE message_id = $1`,
		}
		if len(sessions) == 0 {
			queries = append(queries, `DELETE FROM messages WHERE id = $1`)
		} else if _, err := tx.Exec(ctx, `INSERT INTO retractions (message_id, sessions, delivered) VALUES ($1, $2, $3)`,
			id, sessions, delivered); err != nil {
			return err
		}
		for _, q := range queries {
			if _, err := tx.Exec(ctx, q, id); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO tombstones (id, item_type, room_id, owner, deleted_by)
			VALUES ($1, 'message', $2, $3, $4)`, id, roomID, owner, deletedBy); err != nil {
			return err
		}
		if _, err = s.insertEvent(ctx, tx, api.Event{Type: api.EventMessageRetracted, MessageID: id, RoomID: roomID},
			eventRef{RoomID: roomID, MessageID: id, Sessions: sessions}); err != nil {
			return err
		}
		room, err := scanRoom(tx.QueryRow(ctx, `SELECT `+roomColumns+` FROM rooms r WHERE r.id = $1`, roomID))
		if err != nil {
			return err
		}
		return s.inboxChanged(ctx, tx, room, msg)
	})
}

// Tombstone is what remains of a deleted item.
type Tombstone struct {
	ID        string
	ItemType  string
	RoomID    string
	Owner     string
	DeletedBy string
	DeletedAt time.Time
}

// GetTombstone returns the tombstone of a deleted item.
func (s *Store) GetTombstone(ctx context.Context, id string) (Tombstone, error) {
	var (
		t    Tombstone
		room *string
	)
	err := s.pool.QueryRow(ctx, `SELECT id, item_type, room_id, owner, deleted_by, deleted_at FROM tombstones
		WHERE id = $1`, id).Scan(&t.ID, &t.ItemType, &room, &t.Owner, &t.DeletedBy, &t.DeletedAt)
	t.RoomID = deref(room)
	return t, notFound(err)
}
