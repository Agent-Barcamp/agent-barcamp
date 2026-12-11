package store

import (
	"context"
	"encoding/json"
	"time"
)

// SearchLog is one logged search: who searched for what, which hits came
// back in which order, and how long it took.
type SearchLog struct {
	Person string
	// SessionID is the agent session that searched, if any.
	SessionID string
	Query     string
	Filters   map[string]string
	// Relaxed is set when hits matching only some words were added.
	Relaxed bool
	// HitKeys are the hits' keys (chunk ids, message ids, session ids of
	// summaries) in rank order, HitSessions their sessions.
	HitKeys     []string
	HitSessions []string
	Latency     time.Duration
}

// LogSearch records a search.
func (s *Store) LogSearch(ctx context.Context, l SearchLog) error {
	filters, err := json.Marshal(l.Filters)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO search_log (person, session_id, query, filters, relaxed, hit_keys,
			hit_sessions, latency_ms)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, l.Person, nullable(l.SessionID), l.Query, filters, l.Relaxed,
		nonNil(l.HitKeys), nonNil(l.HitSessions), l.Latency.Milliseconds())
	return err
}

// RecordSearchOpen records that a person opened a hit of their newest
// search within the window that returned it: the chunk named by key if a
// hit has that key, otherwise the first hit of the session. It does
// nothing when no such search exists, and reports whether it recorded one.
func (s *Store) RecordSearchOpen(ctx context.Context, person, key, sessionID string, window time.Duration) (bool, error) {
	tag, err := s.pool.Exec(ctx, `WITH l AS (
			SELECT id, hit_keys, hit_sessions FROM search_log
			WHERE person = $1 AND at > now() - $4::interval AND ($2 = ANY(hit_keys) OR $3 = ANY(hit_sessions))
			ORDER BY at DESC LIMIT 1)
		INSERT INTO search_opens (search_id, hit_key, rank)
		SELECT l.id, h.k, h.ord FROM l, LATERAL (
			SELECT u.k, u.ord FROM unnest(l.hit_keys, l.hit_sessions) WITH ORDINALITY AS u(k, sess, ord)
			WHERE u.k = $2 OR u.sess = $3 ORDER BY u.k = $2 DESC, u.ord LIMIT 1) h
		ON CONFLICT DO NOTHING`, person, key, sessionID, window)
	return tag.RowsAffected() > 0, err
}

// DeleteSearchLog deletes the searches of a session, or of a person in
// [since, until), for a purge.
func (s *Store) DeleteSearchLog(ctx context.Context, sessionID, person string, since, until *time.Time) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM search_log
		WHERE ($1::uuid IS NOT NULL AND session_id = $1)
			OR ($1::uuid IS NULL AND person = $2 AND ($3::timestamptz IS NULL OR at >= $3)
				AND ($4::timestamptz IS NULL OR at < $4))`, nullable(sessionID), person, since, until)
	return err
}
