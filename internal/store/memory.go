package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// Summary is a stored summary in state done.
type Summary struct {
	api.Summary
	Person string
	// Repos are the repositories of the turns the summary was made from,
	// and Unscoped says one of them touched none.
	Repos    []string
	Unscoped bool
}

// GetSummary returns the finished summary of a session.
func (s *Store) GetSummary(ctx context.Context, sessionID string) (Summary, error) {
	var out Summary
	err := s.pool.QueryRow(ctx, `SELECT session_id, person, text, model, created_at, repos, unscoped FROM summaries
		WHERE session_id = $1 AND state = 'done'`, sessionID).
		Scan(&out.SessionID, &out.Person, &out.Text, &out.Model, &out.CreatedAt, &out.Repos, &out.Unscoped)
	return out, notFound(err)
}

// ClaimSummary picks a session that needs a summary and leases it for one
// replica: a session that is not private, ended before endedBefore or was
// last seen before silentBefore without ending, holds turns that are
// scanned or need no scan, none still waiting for a scan, and has no
// summary yet, none being written and fewer than maxAttempts failed ones.
// It returns false when no session waits.
func (s *Store) ClaimSummary(ctx context.Context, endedBefore, silentBefore time.Time, lease time.Duration, maxAttempts int) (Session, bool, error) {
	var id string
	err := s.pool.QueryRow(ctx, `WITH c AS (
			SELECT s.id, s.person FROM sessions s
			WHERE (s.ended_at < $1 OR (s.ended_at IS NULL AND s.last_seen_at < $4)) AND NOT s.private
				AND EXISTS (SELECT 1 FROM turns t WHERE t.session_id = s.id AND t.scan_state <> 'hit')
				AND NOT EXISTS (SELECT 1 FROM turns t WHERE t.session_id = s.id AND t.scan_state = 'pending')
				AND NOT EXISTS (SELECT 1 FROM summaries m WHERE m.session_id = s.id
					AND (m.state = 'done' OR m.claimed_until > now() OR m.attempts >= $3))
			ORDER BY COALESCE(s.ended_at, s.last_seen_at) LIMIT 1)
		INSERT INTO summaries AS m (session_id, person, state, attempts, claimed_until)
		SELECT id, person, 'pending', 1, now() + $2::interval FROM c
		ON CONFLICT (session_id) DO UPDATE SET state = 'pending', attempts = m.attempts + 1,
			claimed_until = excluded.claimed_until
			WHERE m.state <> 'done' AND (m.claimed_until IS NULL OR m.claimed_until < now())
		RETURNING session_id`, endedBefore, lease, maxAttempts, silentBefore).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, false, nil
	}
	if err != nil {
		return Session{}, false, err
	}
	sess, err := s.GetSession(ctx, id)
	return sess, err == nil, err
}

// FinishSummary stores the summary of a claimed session with the
// repositories of the turns it was made from, those not quarantined, and
// whether one of them touched none; it is indexed with them and its
// session's attributes. A summary deleted meanwhile (the turns it came
// from were deleted) is not written.
func (s *Store) FinishSummary(ctx context.Context, sessionID, text, model string) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		attrs, err := sessionAttributes(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		c := chunkContext{attributes: attrs}
		var unscoped bool
		if err := tx.QueryRow(ctx, `SELECT ARRAY(SELECT DISTINCT r FROM turns t, unnest(t.repos) r
				WHERE t.session_id = $1 AND t.scan_state <> 'hit' ORDER BY r),
			EXISTS (SELECT 1 FROM turns t WHERE t.session_id = $1 AND t.scan_state <> 'hit' AND t.repos = '{}')`,
			sessionID).Scan(&c.repos, &unscoped); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE summaries SET state = 'done', text = $2, model = $3, created_at = now(),
			claimed_until = NULL, terms_tsv = to_tsvector('simple', $4), repos = $5, unscoped = $6
			WHERE session_id = $1 AND state = 'pending'`,
			sessionID, text, model, contextTerms(c, text), c.repos, unscoped)
		return err
	})
}

// FailSummary records a failed attempt; the session is tried again after
// backoff.
func (s *Store) FailSummary(ctx context.Context, sessionID string, backoff time.Duration) error {
	_, err := s.pool.Exec(ctx, `UPDATE summaries SET state = 'failed', claimed_until = now() + $2::interval
		WHERE session_id = $1 AND state = 'pending'`, sessionID, backoff)
	return err
}

// SummarizerTokens returns the tokens the summarizer used on a UTC day.
func (s *Store) SummarizerTokens(ctx context.Context, day time.Time) (int64, error) {
	var n int64
	err := s.pool.QueryRow(ctx, `SELECT COALESCE((SELECT tokens FROM summarizer_usage WHERE day = $1), 0)`,
		day.UTC().Format(time.DateOnly)).Scan(&n)
	return n, err
}

// AddSummarizerTokens adds to the tokens used on a UTC day.
func (s *Store) AddSummarizerTokens(ctx context.Context, day time.Time, n int64) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO summarizer_usage (day, tokens) VALUES ($1, $2)
		ON CONFLICT (day) DO UPDATE SET tokens = summarizer_usage.tokens + excluded.tokens`,
		day.UTC().Format(time.DateOnly), n)
	return err
}

// SetPin pins a session until a time, replacing an earlier pin.
func (s *Store) SetPin(ctx context.Context, sessionID, reason, by string, until time.Time) (api.Pin, error) {
	var p api.Pin
	err := s.pool.QueryRow(ctx, `INSERT INTO pins (session_id, reason, pinned_by, until) VALUES ($1, $2, $3, $4)
		ON CONFLICT (session_id) DO UPDATE SET reason = excluded.reason, pinned_by = excluded.pinned_by,
			until = excluded.until, created_at = now()
		RETURNING session_id, reason, pinned_by, created_at, until`, sessionID, reason, by, until).
		Scan(&p.SessionID, &p.Reason, &p.PinnedBy, &p.CreatedAt, &p.Until)
	return p, err
}

// GetPin returns the pin of a session that has not ended.
func (s *Store) GetPin(ctx context.Context, sessionID string) (api.Pin, error) {
	var p api.Pin
	err := s.pool.QueryRow(ctx, `SELECT session_id, reason, pinned_by, created_at, until FROM pins
		WHERE session_id = $1 AND until > now()`, sessionID).
		Scan(&p.SessionID, &p.Reason, &p.PinnedBy, &p.CreatedAt, &p.Until)
	return p, notFound(err)
}

// DeletePin unpins a session.
func (s *Store) DeletePin(ctx context.Context, sessionID string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM pins WHERE session_id = $1`, sessionID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// LogAccess records that reader read transcripts of the sessions, which
// owners maps to their owners.
func (s *Store) LogAccess(ctx context.Context, reader api.Principal, via string, owners map[string]string) error {
	if len(owners) == 0 {
		return nil
	}
	var sessions, people []string
	for id, owner := range owners {
		sessions, people = append(sessions, id), append(people, owner)
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO access_log (owner, session_id, reader, reader_display, via)
		SELECT owner, session_id, $3, $4, $5 FROM unnest($1::uuid[], $2::text[]) AS a(session_id, owner)`,
		sessions, people, reader.Person, reader.DisplayName, via)
	return err
}

// AccessLog returns up to limit reads of the owner's transcripts before a
// time (zero for now), newest first.
func (s *Store) AccessLog(ctx context.Context, owner string, before time.Time, limit int) ([]api.AccessLogEntry, error) {
	if before.IsZero() {
		before = time.Now().Add(time.Second)
	}
	rows, err := s.pool.Query(ctx, `SELECT reader, reader_display, session_id, via, at FROM access_log
		WHERE owner = $1 AND at < $2 ORDER BY at DESC, id DESC LIMIT $3`, owner, before, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.AccessLogEntry, error) {
		var e api.AccessLogEntry
		return e, r.Scan(&e.Reader.Person, &e.Reader.DisplayName, &e.SessionID, &e.Via, &e.At)
	})
}

// MessageIDs returns the ids of the messages a session wrote, or a person
// wrote in [since, until).
func (s *Store) MessageIDs(ctx context.Context, sessionID, person string, since, until *time.Time) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT id FROM messages
		WHERE retracted_at IS NULL AND (($1::uuid IS NOT NULL AND author_session = $1)
			OR ($1::uuid IS NULL AND author_person = $2
				AND ($3::timestamptz IS NULL OR created_at >= $3) AND ($4::timestamptz IS NULL OR created_at < $4)))
		ORDER BY created_at`, nullable(sessionID), person, since, until)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// DeleteSummaries deletes the finished summaries of a person created in
// [since, until), for a purge.
func (s *Store) DeleteSummaries(ctx context.Context, person string, since, until *time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM summaries WHERE person = $1
		AND ($2::timestamptz IS NULL OR created_at >= $2) AND ($3::timestamptz IS NULL OR created_at < $3)`,
		person, since, until)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// retentionBatch bounds the rows one retention statement deletes, so that
// a backlog does not become one huge transaction.
const retentionBatch = 1000

// DeleteExpiredTurns deletes turns created before olderThan, except those
// of sessions pinned beyond now, and queues their object keys for deletion.
func (s *Store) DeleteExpiredTurns(ctx context.Context, olderThan time.Time) (int64, error) {
	var total int64
	for {
		var n int64
		err := s.pool.QueryRow(ctx, `WITH d AS (
				DELETE FROM turns t WHERE (t.session_id, t.turn_seq, t.created_at) IN (
					SELECT x.session_id, x.turn_seq, x.created_at FROM turns x
					WHERE x.created_at < $1
						AND NOT EXISTS (SELECT 1 FROM pins p WHERE p.session_id = x.session_id AND p.until > now())
					LIMIT $2)
				RETURNING t.session_id, t.turn_seq, t.created_at, t.body_key),
			c AS (DELETE FROM turn_chunks k USING d
				WHERE k.session_id = d.session_id AND k.turn_seq = d.turn_seq AND k.created_at = d.created_at),
			q AS (INSERT INTO object_deletions (key) SELECT body_key FROM d WHERE body_key IS NOT NULL
				ON CONFLICT (key) DO UPDATE SET not_before = now())
			SELECT count(*) FROM d`, olderThan, retentionBatch).Scan(&n)
		if err != nil {
			return total, err
		}
		total += n
		if n < retentionBatch {
			return total, nil
		}
	}
}

// DeleteExpiredSummaries deletes summaries created before olderThan,
// except those of sessions pinned beyond now.
func (s *Store) DeleteExpiredSummaries(ctx context.Context, olderThan time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM summaries m WHERE m.created_at < $1
		AND NOT EXISTS (SELECT 1 FROM pins p WHERE p.session_id = m.session_id AND p.until > now())`, olderThan)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// PruneMemory removes access-log entries older than accessLogAge, logged
// searches older than searchLogAge, ended pins and the summarizer's usage
// of past months.
func (s *Store) PruneMemory(ctx context.Context, accessLogAge, searchLogAge time.Duration) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`DELETE FROM access_log WHERE at < now() - $1::interval`, []any{accessLogAge}},
			{`DELETE FROM search_log WHERE at < now() - $1::interval`, []any{searchLogAge}},
			{`DELETE FROM pins WHERE until < now()`, nil},
			{`DELETE FROM summarizer_usage WHERE day < current_date - 31`, nil},
		} {
			if _, err := tx.Exec(ctx, q.sql, q.args...); err != nil {
				return err
			}
		}
		return nil
	})
}
