package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

func collectMessages(rows pgx.Rows, err error) ([]Message, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Message, error) { return scanMessage(r) })
}

// ListThreadMessages returns up to limit messages of a thread in a room
// (the thread's first message and its replies), newest first, with a seq
// below before (0 for the newest).
func (s *Store) ListThreadMessages(ctx context.Context, roomID, threadID string, before int64, limit int) ([]Message, error) {
	return collectMessages(s.pool.Query(ctx, `SELECT `+messageColumns+` FROM messages
		WHERE room_id = $1 AND (id = $2 OR thread_id = $2) AND ($3 = 0 OR seq < $3)
		ORDER BY seq DESC LIMIT $4`, roomID, threadID, before, limit))
}

// ListMessagesByAuthor returns up to limit messages a person or their
// sessions wrote, newest first, with a seq below before (0 for the newest).
func (s *Store) ListMessagesByAuthor(ctx context.Context, person string, before int64, limit int) ([]Message, error) {
	return collectMessages(s.pool.Query(ctx, `SELECT `+messageColumns+` FROM messages
		WHERE author_person = $1 AND ($2 = 0 OR seq < $2) ORDER BY seq DESC LIMIT $3`, person, before, limit))
}

// SessionFilter selects sessions; empty fields match everything.
type SessionFilter struct {
	Repo   string
	Ticket string
	Person string
	// Before lists sessions that started before it; zero lists the newest.
	Before time.Time
	Limit  int
}

// ListSessions returns sessions matching the filter, the most recently
// started first. The caller filters by permission.
func (s *Store) ListSessions(ctx context.Context, f SessionFilter) ([]Session, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+sessionColumns+sessionFrom+`
		WHERE ($1 = '' OR s.repo = $1) AND ($2 = '' OR s.ticket = $2) AND ($3 = '' OR s.person = $3)
			AND ($4::timestamptz IS NULL OR s.started_at < $4)
		ORDER BY s.started_at DESC, s.id LIMIT $5`, f.Repo, f.Ticket, f.Person, nullTime(f.Before), f.Limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Session, error) { return scanSession(r) })
}

// nullTime turns a zero time into SQL NULL.
func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}
