package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// Room is a stored room. Online is not filled in.
type Room struct {
	api.Room
	// DirectPerson is the person taking part in a direct room without a
	// session.
	DirectPerson string
	LastPostAt   *time.Time
}

const roomColumns = `r.id, r.kind, r.key, r.title, r.direct_person, r.closed_at, r.last_post_at`

// roomFields are the scan targets of roomColumns.
func roomFields(r *Room) []any {
	return []any{&r.ID, &r.Kind, &r.Key, &r.Title, &r.DirectPerson, &r.ClosedAt, &r.LastPostAt}
}

func scanRoom(row pgx.Row) (Room, error) {
	var r Room
	err := row.Scan(roomFields(&r)...)
	return r, notFound(err)
}

func collectRooms(rows pgx.Rows, err error) ([]Room, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Room, error) { return scanRoom(r) })
}

// EnsureRoom returns the room of a kind and key, creating it if needed.
func (s *Store) EnsureRoom(ctx context.Context, kind api.RoomKind, key, title string) (Room, error) {
	return scanRoom(s.pool.QueryRow(ctx, `INSERT INTO rooms AS r (kind, key, title) VALUES ($1, $2, $3)
		ON CONFLICT (kind, key) DO UPDATE SET kind = excluded.kind
		RETURNING `+roomColumns, string(kind), key, title))
}

// EnsureDirectRoom returns the direct room of a key, creating it if needed,
// and makes the sessions members. directPerson is the participant without a
// session, if any.
func (s *Store) EnsureDirectRoom(ctx context.Context, key, directPerson string, sessionIDs ...string) (Room, error) {
	var room Room
	err := s.tx(ctx, func(tx pgx.Tx) error {
		var err error
		room, err = scanRoom(tx.QueryRow(ctx, `INSERT INTO rooms AS r (kind, key, direct_person) VALUES ('direct', $1, $2)
			ON CONFLICT (kind, key) DO UPDATE SET kind = excluded.kind
			RETURNING `+roomColumns, key, directPerson))
		if err != nil {
			return err
		}
		for _, id := range sessionIDs {
			if _, err := tx.Exec(ctx, `INSERT INTO memberships (room_id, session_id) VALUES ($1, $2)
				ON CONFLICT DO NOTHING`, room.ID, id); err != nil {
				return err
			}
		}
		return nil
	})
	return room, err
}

// GetRoom returns a room.
func (s *Store) GetRoom(ctx context.Context, id string) (Room, error) {
	return scanRoom(s.pool.QueryRow(ctx, `SELECT `+roomColumns+` FROM rooms r WHERE r.id = $1`, id))
}

// RoomByKey returns the room of a kind and key.
func (s *Store) RoomByKey(ctx context.Context, kind api.RoomKind, key string) (Room, error) {
	return scanRoom(s.pool.QueryRow(ctx, `SELECT `+roomColumns+` FROM rooms r WHERE r.kind = $1 AND r.key = $2`,
		string(kind), key))
}

// ListRooms returns every room that is not direct, and the direct rooms the
// person takes part in. The caller filters by permission.
func (s *Store) ListRooms(ctx context.Context, person string) ([]Room, error) {
	return collectRooms(s.pool.Query(ctx, `SELECT `+roomColumns+` FROM rooms r
		WHERE r.kind <> 'direct' OR r.direct_person = $1 OR EXISTS (
			SELECT 1 FROM memberships m JOIN sessions s ON s.id = m.session_id
			WHERE m.room_id = r.id AND s.person = $1)
		ORDER BY r.kind, r.key`, person))
}

// SessionRooms returns the rooms a session joined.
func (s *Store) SessionRooms(ctx context.Context, sessionID string) ([]Room, error) {
	return collectRooms(s.pool.Query(ctx, `SELECT `+roomColumns+` FROM rooms r
		JOIN memberships m ON m.room_id = r.id WHERE m.session_id = $1 ORDER BY r.kind, r.key`, sessionID))
}

// RoomRepos returns the repositories linked to a task room.
func (s *Store) RoomRepos(ctx context.Context, roomID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT repo FROM room_repos WHERE room_id = $1 ORDER BY repo`, roomID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// DirectParticipants returns the people taking part in a direct room.
func (s *Store) DirectParticipants(ctx context.Context, roomID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT s.person FROM memberships m JOIN sessions s ON s.id = m.session_id
		WHERE m.room_id = $1
		UNION SELECT direct_person FROM rooms WHERE id = $1 AND direct_person <> ''`, roomID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

const linkRepoSQL = `INSERT INTO room_repos (room_id, repo) VALUES ($1, $2) ON CONFLICT DO NOTHING`

// LinkRepo links a repository to a task room: its readers read the room.
func (s *Store) LinkRepo(ctx context.Context, roomID, repo string) error {
	_, err := s.pool.Exec(ctx, linkRepoSQL, roomID, repo)
	return err
}

// RepoLinked reports whether a repository is linked to the room of a ticket.
func (s *Store) RepoLinked(ctx context.Context, ticket, repo string) (bool, error) {
	var linked bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM room_repos rr JOIN rooms r ON r.id = rr.room_id
		WHERE r.kind = 'task' AND r.key = $1 AND rr.repo = $2)`, ticket, repo).Scan(&linked)
	return linked, err
}

// Join makes a session a member of a repo, task or general room. Joining a
// repo or task room past limit such rooms returns ErrRoomLimit. Joining a
// task room links the session's repository to it.
func (s *Store) Join(ctx context.Context, room Room, sess Session, limit int) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM sessions WHERE id = $1 FOR UPDATE`, sess.ID); err != nil {
			return err
		}
		if room.Kind == api.RoomTask && sess.Repo != "" {
			if _, err := tx.Exec(ctx, linkRepoSQL, room.ID, sess.Repo); err != nil {
				return err
			}
		}
		var member bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM memberships WHERE room_id = $1 AND session_id = $2)`,
			room.ID, sess.ID).Scan(&member); err != nil || member {
			return err
		}
		if room.Kind == api.RoomRepo || room.Kind == api.RoomTask {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM memberships m JOIN rooms r ON r.id = m.room_id
				WHERE m.session_id = $1 AND r.kind IN ('repo', 'task')`, sess.ID).Scan(&n); err != nil {
				return err
			}
			if n >= limit {
				return ErrRoomLimit
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO memberships (room_id, session_id) VALUES ($1, $2)`, room.ID, sess.ID); err != nil {
			return err
		}
		return s.presenceEvent(ctx, tx, sess)
	})
}

// Leave removes a session from a room.
func (s *Store) Leave(ctx context.Context, roomID, sessionID string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM memberships WHERE room_id = $1 AND session_id = $2`, roomID, sessionID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// OnlineCounts counts per room the open member sessions seen since since.
func (s *Store) OnlineCounts(ctx context.Context, roomIDs []string, since time.Time) (map[string]int, error) {
	rows, err := s.pool.Query(ctx, `SELECT m.room_id, count(*) FROM memberships m
		JOIN sessions s ON s.id = m.session_id
		WHERE m.room_id = ANY($1::uuid[]) AND s.ended_at IS NULL AND s.last_seen_at >= $2
		GROUP BY m.room_id`, roomIDs, since)
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	var (
		id string
		n  int
	)
	_, err = pgx.ForEachRow(rows, []any{&id, &n}, func() error {
		out[id] = n
		return nil
	})
	return out, err
}

// Members returns the open sessions of a room seen since since.
func (s *Store) Members(ctx context.Context, roomID string, since time.Time) ([]Session, error) {
	return roomMembers(ctx, s.pool, roomID, since)
}

func roomMembers(ctx context.Context, q querier, roomID string, since time.Time) ([]Session, error) {
	rows, err := q.Query(ctx, `SELECT `+sessionColumns+sessionFrom+`
		JOIN memberships m ON m.session_id = s.id
		WHERE m.room_id = $1 AND s.ended_at IS NULL AND s.last_seen_at >= $2
		ORDER BY s.started_at`, roomID, since)
	return collectSessions(rows, err)
}
