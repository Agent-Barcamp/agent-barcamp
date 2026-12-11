package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// Preferences are a person's permanent opt-outs.
type Preferences struct {
	Memory bool
	Chat   bool
}

// GetPreferences returns a person's preferences; both are on by default.
func (s *Store) GetPreferences(ctx context.Context, person string) (Preferences, error) {
	p := Preferences{Memory: true, Chat: true}
	err := s.pool.QueryRow(ctx, `SELECT memory, chat FROM preferences WHERE person = $1`, person).Scan(&p.Memory, &p.Chat)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return p, err
}

// SetPreferences stores a person's preferences. Turning chat off takes the
// person's open sessions out of their rooms, so they appear in no presence
// and receive no messages.
func (s *Store) SetPreferences(ctx context.Context, person string, p Preferences) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO preferences (person, memory, chat) VALUES ($1, $2, $3)
			ON CONFLICT (person) DO UPDATE SET memory = excluded.memory, chat = excluded.chat, updated_at = now()`,
			person, p.Memory, p.Chat); err != nil {
			return err
		}
		if p.Chat {
			return nil
		}
		_, err := tx.Exec(ctx, `DELETE FROM memberships m USING sessions s
			WHERE s.id = m.session_id AND s.person = $1 AND s.ended_at IS NULL`, person)
		return err
	})
}
