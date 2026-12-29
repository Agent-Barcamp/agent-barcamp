package store

import (
	"context"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// ScopeMessages returns, newest first, up to limit messages about one of the
// scopes, about what they cover or about what covers them, with a seq below
// before (0 for the newest), none of the rooms in hidden and none of the ids
// in skip. It does not check permissions.
func (s *Store) ScopeMessages(ctx context.Context, sc api.Scope, before int64, hidden, skip []string, limit int) ([]RoomMessage, error) {
	if before <= 0 {
		before = math.MaxInt64
	}
	kinds, repos, keys, prefixes, every := scopeArrays([]api.Scope{sc}, true)
	// each arm finds its messages in a scope index and passes on only its
	// newest
	arms := scopeArms(`SELECT id, created_at, seq FROM messages WHERE retracted_at IS NULL AND seq < $7
		AND room_id <> ALL($8::uuid[]) AND id <> ALL($9::uuid[])`, `ORDER BY seq DESC LIMIT $1`)
	return collectRoomMessages(s.pool.Query(ctx, `SELECT `+messageColumns+`, `+roomColumns+`
		FROM (SELECT x.id, x.created_at FROM `+arms+` ORDER BY x.seq DESC LIMIT $1) h
		JOIN messages ON messages.id = h.id AND messages.created_at = h.created_at
		JOIN rooms r ON r.id = messages.room_id
		ORDER BY messages.seq DESC`,
		limit, kinds, repos, keys, prefixes, every, before, nonNil(hidden), nonNil(skip)))
}

// PastResponsibilities returns, latest first, one responsibility that ended
// for each session that held the scope, or what it covers or is covered by,
// and holds none of these now. Of its Session, private ones and those of
// people with chat off are left out. ExpiresAt is when it ended. It does not
// check permissions.
func (s *Store) PastResponsibilities(ctx context.Context, sc api.Scope, limit int) ([]Responsibility, error) {
	kinds, repos, keys, prefixes, every := scopeArrays([]api.Scope{sc}, true)
	// joined to the arms, not filtered by their ids, so that the index alone
	// reads the tables
	arms := func(table string) string {
		return `(SELECT x.* FROM ` + scopeArms(`SELECT * FROM `+table+` WHERE true`, "") + `)`
	}
	rows, err := s.pool.Query(ctx, `WITH held AS (SELECT r.session_id FROM `+arms("responsibilities")+` r
			JOIN sessions s ON s.id = r.session_id WHERE `+activeSQL+`)
		SELECT p.scope_kind, p.scope_repo, p.scope_key, p.kind, p.linked_repo, p.ended_at, `+sessionColumns+`
		FROM (SELECT * FROM (
				SELECT DISTINCT ON (p.session_id) p.*
				FROM `+arms("past_responsibilities")+` p JOIN sessions s ON s.id = p.session_id
				WHERE NOT s.private AND NOT EXISTS (SELECT 1 FROM preferences o WHERE o.person = s.person AND NOT o.chat)
					AND NOT EXISTS (SELECT 1 FROM held h WHERE h.session_id = p.session_id)
				ORDER BY p.session_id, p.ended_at DESC) x
			ORDER BY ended_at DESC LIMIT $1) p
		JOIN sessions s ON s.id = p.session_id
		ORDER BY p.ended_at DESC`, limit, kinds, repos, keys, prefixes, every)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Responsibility, error) {
		var r Responsibility
		err := row.Scan(append([]any{&r.Scope.Kind, &r.Scope.Repo, &r.Scope.Key, &r.Kind, &r.LinkedRepo, &r.ExpiresAt},
			sessionFields(&r.Session)...)...)
		r.Session.finish()
		if r.Scope.Kind == api.ScopeRepo {
			r.Scope.Key = ""
		}
		return r, err
	})
}

// ForgetPastResponsibilities deletes the history of what a session held, or
// of what a person's sessions held at some time in [since, until).
func (s *Store) ForgetPastResponsibilities(ctx context.Context, sessionID, person string, since, until *time.Time) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM past_responsibilities r USING sessions s WHERE s.id = r.session_id
		AND (($1::uuid IS NOT NULL AND r.session_id = $1) OR ($1::uuid IS NULL AND s.person = $2
			AND ($3::timestamptz IS NULL OR r.ended_at >= $3) AND ($4::timestamptz IS NULL OR r.created_at < $4)))`,
		nullable(sessionID), person, since, until)
	return err
}

// PrunePastResponsibilities deletes what ended longer ago than keep.
func (s *Store) PrunePastResponsibilities(ctx context.Context, keep time.Duration) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM past_responsibilities WHERE ended_at < now() - $1::interval`, keep)
	return err
}
