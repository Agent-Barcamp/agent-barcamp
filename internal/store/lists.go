package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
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
func (s *Store) ListThreadMessages(ctx context.Context, roomID, threadID string, before, after int64, limit int) ([]Message, error) {
	return collectMessages(s.pool.Query(ctx, `SELECT `+messageColumns+` FROM messages
		WHERE room_id = $1 AND (id = $2 OR thread_id = $2) AND retracted_at IS NULL
			AND ($3 = 0 OR seq < $3) AND seq > $5
		ORDER BY seq DESC LIMIT $4`, roomID, threadID, before, limit, after))
}

// ListMessagesByAuthor returns up to limit messages a person or their
// sessions wrote, newest first, with a seq below before (0 for the newest).
func (s *Store) ListMessagesByAuthor(ctx context.Context, person string, before int64, limit int) ([]Message, error) {
	return collectMessages(s.pool.Query(ctx, `SELECT `+messageColumns+` FROM messages
		WHERE author_person = $1 AND retracted_at IS NULL AND ($2 = 0 OR seq < $2) ORDER BY seq DESC LIMIT $3`, person, before, limit))
}

// SessionFilter selects sessions; empty fields match everything.
type SessionFilter struct {
	// Repo selects the sessions that worked in a repository.
	Repo   string
	Person string
	// Attributes must all match; see attributeMatch.
	Attributes []api.AttributeFilter
	// Own lists the owners whose owner-only attributes the filter matches.
	Own []string
	// States selects sessions in any of them; none selects all. A session
	// that has not ended and was last heard from before AwayBefore is away.
	States     []api.SessionState
	AwayBefore time.Time
	// Before lists sessions that started before it; zero lists the newest.
	Before time.Time
	Limit  int
}

// sessionMatch is the condition of the SessionFilter fields that select
// sessions, its parameters $1 to $6 being those of args.
var sessionMatch = `($1 = '' OR $1 = ANY(s.repos)) AND ` + attributeMatch("s", "$2", "$4") + ` AND ($3 = '' OR s.person = $3)
	AND (cardinality($5::text[]) = 0 OR CASE WHEN s.state <> 'ended' AND s.last_seen_at < $6 THEN 'away' ELSE s.state END = ANY($5))`

func (f SessionFilter) args() []any {
	states := make([]string, len(f.States))
	for i, st := range f.States {
		states[i] = string(st)
	}
	return []any{f.Repo, attributeFilters(f.Attributes), f.Person, nonNil(f.Own), states, f.AwayBefore}
}

// ListSessions returns sessions matching the filter, the most recently
// started first. The caller filters by permission.
func (s *Store) ListSessions(ctx context.Context, f SessionFilter) ([]Session, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+sessionColumns+sessionFrom+`
		WHERE `+sessionMatch+` AND ($7::timestamptz IS NULL OR s.started_at < $7)
		ORDER BY s.started_at DESC, s.id LIMIT $8`, append(f.args(), nullTime(f.Before), f.Limit)...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Session, error) { return scanSession(r) })
}

// SessionGroup counts sessions that share who may read them: their owner
// and repositories.
type SessionGroup struct {
	Session
	Count int
}

// CountSessions counts the sessions matching the filter, Before and Limit
// aside, grouped by what permission depends on, so that the caller checks
// each group once. Of its Session only Owner.Person, Repo and Repos are set.
func (s *Store) CountSessions(ctx context.Context, f SessionFilter) ([]SessionGroup, error) {
	rows, err := s.pool.Query(ctx, `SELECT s.person, CASE WHEN cardinality(s.repos) = 0 THEN s.repo ELSE '' END, s.repos, count(*)`+
		sessionFrom+` WHERE `+sessionMatch+` GROUP BY 1, 2, 3`, f.args()...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (SessionGroup, error) {
		var g SessionGroup
		err := r.Scan(&g.Owner.Person, &g.Repo, &g.Repos, &g.Count)
		return g, err
	})
}

// attributeMatch is the SQL condition that session s has every attribute
// of the JSON array of filters in parameter filters. A value visible only
// to its owner matches only for the owners in the text array parameter
// own, so a filter cannot probe it.
func attributeMatch(s, filters, own string) string {
	return `NOT EXISTS (SELECT 1 FROM jsonb_array_elements(` + filters + `::jsonb) f WHERE NOT (
		` + s + `.attributes @> jsonb_build_array(f || '{"visibility": "readers"}')
		OR (` + s + `.person = ANY(` + own + `::text[]) AND ` + s + `.attributes @> jsonb_build_array(f))))`
}

// attributeFilters encodes filters for attributeMatch.
func attributeFilters(filters []api.AttributeFilter) string {
	if filters == nil {
		filters = []api.AttributeFilter{}
	}
	b, _ := json.Marshal(filters)
	return string(b)
}

// nullTime turns a zero time into SQL NULL.
func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}
