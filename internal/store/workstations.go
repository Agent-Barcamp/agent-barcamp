package store

import (
	"context"
	"crypto/sha256"
	"time"

	"github.com/jackc/pgx/v5"
)

// Workstation is an enrolled workstation and the person it acts for.
type Workstation struct {
	ID          string
	Person      string
	DisplayName string
	Groups      []string
	Name        string
	CreatedAt   time.Time
	LastSeenAt  *time.Time
	RevokedAt   *time.Time
	// GroupsRefreshedAt is when Groups last came from the identity
	// provider.
	GroupsRefreshedAt time.Time
}

const workstationColumns = `id, person, display_name, groups, name, created_at, last_seen_at, revoked_at, groups_refreshed_at`

func scanWorkstation(row pgx.Row) (Workstation, error) {
	var w Workstation
	err := row.Scan(&w.ID, &w.Person, &w.DisplayName, &w.Groups, &w.Name, &w.CreatedAt, &w.LastSeenAt, &w.RevokedAt,
		&w.GroupsRefreshedAt)
	return w, notFound(err)
}

// NewWorkstation is what enrolment knows about a new workstation.
type NewWorkstation struct {
	Person      string
	DisplayName string
	Groups      []string
	Name        string
	// CredentialHash is the SHA-256 of the credential.
	CredentialHash []byte
	// Replace revokes another workstation of the person with the same name.
	Replace bool
	// RefreshToken is the sealed refresh token of the helper's sign-in, or
	// empty.
	RefreshToken string
}

// CreateWorkstation enrols a workstation. It returns ErrNameTaken if the
// person has an active workstation of that name and Replace is false.
func (s *Store) CreateWorkstation(ctx context.Context, n NewWorkstation) (Workstation, error) {
	var w Workstation
	err := s.tx(ctx, func(tx pgx.Tx) error {
		if n.Replace {
			if _, err := tx.Exec(ctx, `UPDATE workstations SET revoked_at = now()
				WHERE person = $1 AND name = $2 AND revoked_at IS NULL`, n.Person, n.Name); err != nil {
				return err
			}
		}
		var err error
		w, err = scanWorkstation(tx.QueryRow(ctx, `INSERT INTO workstations
			(person, display_name, groups, name, credential_sha256, refresh_token) VALUES ($1, $2, $3, $4, $5, $6)
			RETURNING `+workstationColumns, n.Person, n.DisplayName, nonNil(n.Groups), n.Name, n.CredentialHash,
			nullable(n.RefreshToken)))
		return err
	})
	if isUniqueViolation(err) {
		return Workstation{}, ErrNameTaken
	}
	return w, err
}

// EnsureDevWorkstation returns the workstation named "dev" that development
// authentication uses for a person, creating it if needed.
func (s *Store) EnsureDevWorkstation(ctx context.Context, person string, groups []string) (Workstation, error) {
	hash := sha256.Sum256([]byte("dev\x00" + person))
	return scanWorkstation(s.pool.QueryRow(ctx, `INSERT INTO workstations
		(person, display_name, groups, name, credential_sha256) VALUES ($1, $1, $2, 'dev', $3)
		ON CONFLICT (credential_sha256) DO UPDATE SET groups = excluded.groups, revoked_at = NULL,
			groups_refreshed_at = now()
		RETURNING `+workstationColumns, person, nonNil(groups), hash[:]))
}

// ServiceWorkstationPrefix starts the name of the workstation of an
// in-cluster agent's service, before the service's name. Only one whose
// person is a team is a service's: a person may call theirs anything.
const ServiceWorkstationPrefix = "service:"

// EnsureServiceWorkstation returns the workstation an in-cluster agent's
// service acts through, creating it if needed. It has no credential anyone
// can present: the service authenticates with its service-account token.
func (s *Store) EnsureServiceWorkstation(ctx context.Context, service, person string) (Workstation, error) {
	hash := sha256.Sum256([]byte("service\x00" + service))
	return scanWorkstation(s.pool.QueryRow(ctx, `INSERT INTO workstations
		(person, display_name, name, credential_sha256) VALUES ($1, $2, $3, $4)
		ON CONFLICT (credential_sha256) DO UPDATE SET person = excluded.person, revoked_at = NULL, last_seen_at = now()
		RETURNING `+workstationColumns, person, service, ServiceWorkstationPrefix+service, hash[:]))
}

// WorkstationByCredential finds the active workstation of a credential hash.
func (s *Store) WorkstationByCredential(ctx context.Context, hash []byte) (Workstation, error) {
	return scanWorkstation(s.pool.QueryRow(ctx, `UPDATE workstations SET last_seen_at = now()
		WHERE credential_sha256 = $1 AND revoked_at IS NULL
		RETURNING `+workstationColumns, hash))
}

// GetWorkstation returns a workstation, revoked or not.
func (s *Store) GetWorkstation(ctx context.Context, id string) (Workstation, error) {
	return scanWorkstation(s.pool.QueryRow(ctx, `SELECT `+workstationColumns+` FROM workstations WHERE id = $1`, id))
}

// ListWorkstations lists a person's active workstations.
func (s *Store) ListWorkstations(ctx context.Context, person string) ([]Workstation, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+workstationColumns+` FROM workstations
		WHERE person = $1 AND revoked_at IS NULL ORDER BY name`, person)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Workstation, error) { return scanWorkstation(r) })
}

// RevokeWorkstation revokes a workstation's credential and ends its sessions.
func (s *Store) RevokeWorkstation(ctx context.Context, id string) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE workstations SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL`, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		// those stopped for their silence are over for good too
		_, err = tx.Exec(ctx, `UPDATE sessions SET state = 'ended', ended_at = COALESCE(ended_at, now()), silent_end = NULL
			WHERE workstation_id = $1 AND (ended_at IS NULL OR silent_end IS NOT NULL)`, id)
		return err
	})
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
