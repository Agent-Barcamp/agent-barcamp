package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// WebSession is a person signed in to the web UI.
type WebSession struct {
	Person            string
	DisplayName       string
	Groups            []string
	CSRFToken         string
	GroupsRefreshedAt time.Time
	ExpiresAt         time.Time
}

// NewWebSession is a web sign-in to store.
type NewWebSession struct {
	// IDHash is the SHA-256 of the session cookie's value.
	IDHash      []byte
	Person      string
	DisplayName string
	Groups      []string
	CSRFToken   string
	// RefreshToken is sealed, or empty.
	RefreshToken string
	ExpiresAt    time.Time
}

// CreateWebSession stores a web sign-in.
func (s *Store) CreateWebSession(ctx context.Context, n NewWebSession) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO web_sessions
		(id_sha256, person, display_name, groups, csrf_token, refresh_token, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		n.IDHash, n.Person, n.DisplayName, nonNil(n.Groups), n.CSRFToken, nullable(n.RefreshToken), n.ExpiresAt)
	return err
}

// WebSessionByID returns the unexpired web session of a cookie hash.
func (s *Store) WebSessionByID(ctx context.Context, idHash []byte) (WebSession, error) {
	var w WebSession
	err := s.pool.QueryRow(ctx, `SELECT person, display_name, groups, csrf_token, groups_refreshed_at, expires_at
		FROM web_sessions WHERE id_sha256 = $1 AND expires_at > now()`, idHash).
		Scan(&w.Person, &w.DisplayName, &w.Groups, &w.CSRFToken, &w.GroupsRefreshedAt, &w.ExpiresAt)
	return w, notFound(err)
}

// DeleteWebSession signs a web session out.
func (s *Store) DeleteWebSession(ctx context.Context, idHash []byte) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM web_sessions WHERE id_sha256 = $1`, idHash)
	return err
}

// DeleteExpiredWebSessions removes expired web sessions and returns how
// many went.
func (s *Store) DeleteExpiredWebSessions(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM web_sessions WHERE expires_at <= now()`)
	return tag.RowsAffected(), err
}

// SetPersonGroups stores groups fresh from the identity provider for every
// active workstation and web session of a person, as a web sign-in learns
// them.
func (s *Store) SetPersonGroups(ctx context.Context, person, displayName string, groups []string) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		for _, q := range []string{
			`UPDATE workstations SET groups = $2, display_name = $3, groups_refreshed_at = now()
				WHERE person = $1 AND revoked_at IS NULL`,
			`UPDATE web_sessions SET groups = $2, display_name = $3, groups_refreshed_at = now()
				WHERE person = $1 AND expires_at > now()`,
		} {
			if _, err := tx.Exec(ctx, q, person, nonNil(groups), displayName); err != nil {
				return err
			}
		}
		return nil
	})
}

// RefreshKind names what holds a refresh token.
type RefreshKind int

// Holders of refresh tokens.
const (
	RefreshWorkstations RefreshKind = iota
	RefreshWebSessions
)

// refreshTables maps each kind to its table, key column and liveness
// condition. Only these fixed strings are ever put into SQL.
var refreshTables = map[RefreshKind]struct{ table, key, alive string }{
	RefreshWorkstations: {"workstations", "id", "revoked_at IS NULL"},
	RefreshWebSessions:  {"web_sessions", "id_sha256", "expires_at > now()"},
}

// RefreshTarget is a holder of a refresh token that is due.
type RefreshTarget struct {
	Person string
	// RefreshToken is sealed.
	RefreshToken string
}

// RefreshResult is the outcome of refreshing a target.
type RefreshResult struct {
	DisplayName string
	Groups      []string
	// RefreshToken is the sealed token to keep.
	RefreshToken string
}

// RefreshNext refreshes the groups of one holder whose groups were last
// refreshed, or last attempted, before dueBefore. It locks the row while fn
// talks to the identity provider, so no two replicas use one refresh token
// at the same time (providers that rotate refresh tokens revoke them on
// reuse). On success the groups and the token are replaced; on failure only
// the attempt is recorded and the stored groups stay until they are too old
// to count. It reports whether a holder was due.
func (s *Store) RefreshNext(ctx context.Context, kind RefreshKind, dueBefore time.Time,
	fn func(context.Context, RefreshTarget) (RefreshResult, error)) (bool, error) {
	t, ok := refreshTables[kind]
	if !ok {
		return false, fmt.Errorf("unknown refresh kind %d", kind)
	}
	var due bool
	err := s.tx(ctx, func(tx pgx.Tx) error {
		var (
			key    any
			target RefreshTarget
		)
		err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT %[2]s, person, refresh_token FROM %[1]s
			WHERE refresh_token IS NOT NULL AND %[3]s AND COALESCE(refresh_attempted_at, groups_refreshed_at) < $1
			ORDER BY COALESCE(refresh_attempted_at, groups_refreshed_at) LIMIT 1 FOR UPDATE SKIP LOCKED`,
			t.table, t.key, t.alive), dueBefore).Scan(&key, &target.Person, &target.RefreshToken)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		due = true
		res, ferr := fn(ctx, target)
		if ferr != nil {
			_, err = tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET refresh_attempted_at = now() WHERE %s = $1`, t.table, t.key), key)
			return err
		}
		_, err = tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET groups = $2, display_name = $3, refresh_token = $4,
			groups_refreshed_at = now(), refresh_attempted_at = NULL WHERE %s = $1`, t.table, t.key),
			key, nonNil(res.Groups), res.DisplayName, res.RefreshToken)
		return err
	})
	return due, err
}
