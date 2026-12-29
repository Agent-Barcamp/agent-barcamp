package store

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
)

func monthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// partitionedTables are the tables partitioned by month of created_at.
var partitionedTables = []string{"messages", "turns", "turn_chunks"}

func partitionName(table string, month time.Time) string {
	return fmt.Sprintf("%s_y%04dm%02d", table, month.Year(), int(month.Month()))
}

var partitionPattern = regexp.MustCompile(`^(messages|turns|turn_chunks)_y(\d{4})m(\d{2})$`)

// EnsurePartitions creates the partitions of every partitioned table for
// the month of now and the following ahead months.
func (s *Store) EnsurePartitions(ctx context.Context, now time.Time, ahead int) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sqlXactLock, lockPartition); err != nil {
			return err
		}
		m := monthStart(now)
		for _, table := range partitionedTables {
			for i := 0; i <= ahead; i++ {
				from, to := m.AddDate(0, i, 0), m.AddDate(0, i+1, 0)
				name := partitionName(table, from)
				sql := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s PARTITION OF %s FOR VALUES FROM ('%s') TO ('%s')`,
					pgx.Identifier{name}.Sanitize(), pgx.Identifier{table}.Sanitize(),
					from.Format(time.RFC3339), to.Format(time.RFC3339))
				if _, err := tx.Exec(ctx, sql); err != nil {
					return fmt.Errorf("create partition %s: %w", name, err)
				}
			}
		}
		return nil
	})
}

// DropEmptyPartitions drops the partitions of months before now's month
// that hold no rows any more, and returns their names.
func (s *Store) DropEmptyPartitions(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT p.relname, c.relname FROM pg_inherits i
		JOIN pg_class c ON c.oid = i.inhrelid
		JOIN pg_class p ON p.oid = i.inhparent
		WHERE p.relname = ANY($1) AND p.relnamespace = to_regnamespace(current_schema())::oid
		ORDER BY c.relname`, partitionedTables)
	if err != nil {
		return nil, err
	}
	type partition struct{ table, name string }
	parts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (partition, error) {
		var p partition
		return p, r.Scan(&p.table, &p.name)
	})
	if err != nil {
		return nil, err
	}
	month := monthStart(now)
	var dropped []string
	for _, p := range parts {
		name := p.name
		if !partitionPattern.MatchString(name) || name >= partitionName(p.table, month) {
			continue
		}
		err := s.tx(ctx, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, sqlXactLock, lockPartition); err != nil {
				return err
			}
			ident := pgx.Identifier{name}.Sanitize()
			var empty bool
			if err := tx.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM `+ident+`)`).Scan(&empty); err != nil || !empty {
				return err
			}
			if _, err := tx.Exec(ctx, `DROP TABLE `+ident); err != nil {
				return err
			}
			dropped = append(dropped, name)
			return nil
		})
		if err != nil {
			return dropped, fmt.Errorf("drop partition %s: %w", name, err)
		}
	}
	return dropped, nil
}

// DeleteExpiredMessages deletes messages past their expiry, except in open
// task rooms, whose expiry is only fixed when they close, and retracted
// messages, which their retraction job deletes.
func (s *Store) DeleteExpiredMessages(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM messages m WHERE m.expires_at < now() AND m.retracted_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM rooms r WHERE r.id = m.room_id AND r.kind = 'task' AND r.closed_at IS NULL)`)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// Prune removes events, deliveries and idempotency keys older than
// eventAge (whom a pruned delivery reached is kept in scope_seen, as deleting
// the message must still tell them), dismissals of messages that are gone, and tombstones older
// than tombstoneAge. Pruned events move the
// event horizon, below which cursors have expired.
func (s *Store) Prune(ctx context.Context, eventAge, tombstoneAge time.Duration) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		for _, q := range []struct {
			sql string
			age time.Duration
		}{
			{`WITH d AS (DELETE FROM events WHERE at < now() - $1::interval RETURNING seq)
				UPDATE event_horizon SET pruned_through = GREATEST(pruned_through, COALESCE((SELECT max(seq) FROM d), 0))`, eventAge},
			{`WITH d AS (DELETE FROM deliveries WHERE created_at < now() - $1::interval
				RETURNING session_id, message_id, created_at)
				INSERT INTO scope_seen (session_id, item_id, seen_at) SELECT * FROM d ON CONFLICT DO NOTHING`, eventAge},
			{`DELETE FROM idempotency_keys WHERE created_at < now() - $1::interval`, eventAge},
			{`DELETE FROM inbox_dismissals d WHERE d.dismissed_at < now() - $1::interval
				AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.id = d.message_id)`, eventAge},
			{`DELETE FROM tombstones WHERE deleted_at < now() - $1::interval`, tombstoneAge},
		} {
			if _, err := tx.Exec(ctx, q.sql, q.age); err != nil {
				return err
			}
		}
		return nil
	})
}

// OpenTaskRooms returns the task rooms that are not closed.
func (s *Store) OpenTaskRooms(ctx context.Context) ([]Room, error) {
	return collectRooms(s.pool.Query(ctx, `SELECT `+roomColumns+` FROM rooms r
		WHERE r.kind = 'task' AND r.closed_at IS NULL ORDER BY r.key`))
}

// IdleTaskRooms returns the open task rooms without a post since since.
func (s *Store) IdleTaskRooms(ctx context.Context, since time.Time) ([]Room, error) {
	return collectRooms(s.pool.Query(ctx, `SELECT `+roomColumns+` FROM rooms r
		WHERE r.kind = 'task' AND r.closed_at IS NULL AND COALESCE(r.last_post_at, r.created_at) < $1
		ORDER BY r.key`, since))
}

// ReopenRoom reopens a closed room. Its messages keep the expiry set at
// closing, but expiry does not apply while a task room is open.
func (s *Store) ReopenRoom(ctx context.Context, roomID string) (Room, error) {
	return scanRoom(s.pool.QueryRow(ctx, `UPDATE rooms r SET closed_at = NULL, last_post_at = now()
		WHERE r.id = $1 RETURNING `+roomColumns, roomID))
}

// CloseRoom closes a room and fixes the expiry of its messages to retention
// after now. It reports false if the room was closed already.
func (s *Store) CloseRoom(ctx context.Context, roomID string, retention time.Duration) (bool, error) {
	closed := false
	err := s.tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE rooms SET closed_at = now() WHERE id = $1 AND closed_at IS NULL`, roomID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE messages SET expires_at = now() + $2::interval WHERE room_id = $1`,
			roomID, retention); err != nil {
			return err
		}
		closed = true
		return nil
	})
	return closed, err
}
