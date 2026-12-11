package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// Errors of session memory.
var (
	ErrSessionPrivate = errors.New("session is private")
	ErrNotQuarantined = errors.New("turn is not quarantined")
)

// Scan states of a turn.
const (
	ScanNone     = "none"
	ScanPending  = "pending"
	ScanClean    = "clean"
	ScanHit      = "hit"
	ScanReleased = "released"
)

// Bodies keeps turn bodies too large for the database in object storage.
type Bodies interface {
	// Save stores the body of a turn created in month and returns its key,
	// or "" to keep the body in the database.
	Save(ctx context.Context, month time.Time, sessionID string, turnSeq int64, data []byte) (string, error)
	// Load returns the body stored under key.
	Load(ctx context.Context, key string) ([]byte, error)
}

// Turn is a stored turn without its entries; Entries loads them.
type Turn struct {
	api.Turn
	ScanState string
	// ScanAttempts counts the claims of the current scan.
	ScanAttempts int
	EntryKeys    []string
	BodyKey      string
	body         []byte
}

const turnColumns = `t.id, t.session_id, t.turn_seq, t.person, t.created_at, t.updated_at, t.entry_keys,
	t.redactions, t.body, t.body_key, t.scan_state, t.scan_attempts, t.quarantine_rules, t.quarantine_findings, t.repos`

func scanTurn(row pgx.Row) (Turn, error) {
	var (
		t          Turn
		redactions []byte
		key        *string
	)
	err := row.Scan(&t.ID, &t.SessionID, &t.TurnSeq, &t.Owner.Person, &t.CreatedAt, &t.UpdatedAt, &t.EntryKeys,
		&redactions, &t.body, &key, &t.ScanState, &t.ScanAttempts, &t.QuarantineRules, &t.Findings, &t.Repos)
	if err != nil {
		return Turn{}, notFound(err)
	}
	t.Owner.SessionID, t.BodyKey = t.SessionID, deref(key)
	t.Quarantined = t.ScanState == ScanHit
	if len(t.QuarantineRules) == 0 {
		t.QuarantineRules = nil
	}
	if !t.Quarantined || len(t.Findings) == 0 {
		t.Findings = nil
	}
	if err := json.Unmarshal(redactions, &t.Redactions); err != nil {
		return Turn{}, err
	}
	if len(t.Redactions) == 0 {
		t.Redactions = nil
	}
	return t, nil
}

func collectTurns(rows pgx.Rows, err error) ([]Turn, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Turn, error) { return scanTurn(r) })
}

// Entries returns the turn's entries, loading its body from object storage
// if it lives there.
func (t Turn) Entries(ctx context.Context, bodies Bodies) ([]api.TranscriptEntry, error) {
	data := t.body
	if t.BodyKey != "" {
		if bodies == nil {
			return nil, errors.New("turn body is in object storage, which is not configured")
		}
		var err error
		if data, err = bodies.Load(ctx, t.BodyKey); err != nil {
			return nil, err
		}
	}
	var entries []api.TranscriptEntry
	return entries, json.Unmarshal(data, &entries)
}

// TurnText joins the entries' contents into one text, as search and the
// scanners see it.
func TurnText(entries []api.TranscriptEntry) string {
	var b strings.Builder
	for _, e := range entries {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(e.Role)
		b.WriteString(": ")
		b.WriteString(e.SubagentText())
	}
	return b.String()
}

// sumRedactions adds up the redaction counts of the entries per rule.
func sumRedactions(entries []api.TranscriptEntry) []api.Redaction {
	counts := map[string]int{}
	for _, e := range entries {
		for _, r := range e.Redactions {
			counts[r.Rule] += r.Count
		}
	}
	out := make([]api.Redaction, 0, len(counts))
	for rule, n := range counts {
		out = append(out, api.Redaction{Rule: rule, Count: n})
	}
	slices.SortFunc(out, func(a, b api.Redaction) int { return strings.Compare(a.Rule, b.Rule) })
	return out
}

// TurnUpload is one upload of a turn.
type TurnUpload struct {
	SessionID string
	TurnSeq   int64
	Entries   []api.TranscriptEntry
	// Repos are the repositories the turn touched, which join those the
	// stored turn has; nil gives it the session's repository.
	Repos []string
	// Scan marks new content for the server's re-scan.
	Scan bool
}

// UpsertTurn stores a turn, or adds the entries whose keys it does not hold
// yet and the repositories to the stored turn, so that retries are no-ops.
// The session's repositories gain the turn's. It reports whether anything
// changed. Uploads to a private session fail with
// ErrSessionPrivate. A body that bodies saves to object storage replaces the
// previous object, whose key is queued for deletion. The turn's search
// chunks are rewritten in the same transaction.
func (s *Store) UpsertTurn(ctx context.Context, up TurnUpload, bodies Bodies) (Turn, bool, error) {
	var (
		out     Turn
		changed bool
	)
	err := s.tx(ctx, func(tx pgx.Tx) error {
		var (
			person, repo string
			private      bool
			c            chunkContext
		)
		// The row lock serializes uploads of a session, which keeps
		// (session_id, turn_seq) unique across partitions.
		if err := tx.QueryRow(ctx, `SELECT person, private, repo, attributes FROM sessions WHERE id = $1 FOR UPDATE`,
			up.SessionID).Scan(&person, &private, &repo, &c.attributes); err != nil {
			return notFound(err)
		}
		if private {
			return ErrSessionPrivate
		}
		repos := up.Repos
		if repos == nil {
			repos = []string{repo}
		}
		existing, err := scanTurn(tx.QueryRow(ctx, `SELECT `+turnColumns+` FROM turns t
			WHERE t.session_id = $1 AND t.turn_seq = $2`, up.SessionID, up.TurnSeq))
		found := err == nil
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		entries := up.Entries
		createdAt := time.Now().UTC()
		c.repos = api.UnionRepos(nil, repos)
		if found {
			c.repos = api.UnionRepos(existing.Repos, repos)
			have := map[string]bool{}
			for _, k := range existing.EntryKeys {
				have[k] = true
			}
			var add []api.TranscriptEntry
			for _, e := range up.Entries {
				if !have[e.Key] {
					add = append(add, e)
				}
			}
			if len(add) == 0 && slices.Equal(c.repos, existing.Repos) {
				out = existing
				return nil
			}
			if entries, err = existing.Entries(ctx, bodies); err != nil {
				return err
			}
			entries = append(entries, add...)
			createdAt = existing.CreatedAt
		}
		data, err := json.Marshal(entries)
		if err != nil {
			return err
		}
		key, inline, err := saveBody(ctx, bodies, createdAt, up.SessionID, up.TurnSeq, data)
		if err != nil {
			return err
		}
		keys := make([]string, len(entries))
		for i, e := range entries {
			keys[i] = e.Key
		}
		redactions, err := json.Marshal(sumRedactions(entries))
		if err != nil {
			return err
		}
		scanState := ScanNone
		if up.Scan {
			scanState = ScanPending
		}
		if found {
			out, err = scanTurn(tx.QueryRow(ctx, `UPDATE turns t SET updated_at = now(), entry_keys = $4,
					redactions = $5, body = $6, body_key = $7, body_size = $8, index_text = '', chunked = true, repos = $10,
					scan_state = CASE WHEN t.scan_state = 'hit' THEN 'hit' ELSE $9 END,
					scan_lease = NULL, scan_attempts = 0
				WHERE t.session_id = $1 AND t.turn_seq = $2 AND t.created_at = $3
				RETURNING `+turnColumns,
				up.SessionID, up.TurnSeq, createdAt, keys, redactions, inline, nullable(key), len(data), scanState,
				c.repos))
			if err != nil {
				return err
			}
			if existing.BodyKey != "" && existing.BodyKey != key {
				if err := queueObjectDeletions(ctx, tx, []string{existing.BodyKey}); err != nil {
					return err
				}
			}
		} else {
			out, err = scanTurn(tx.QueryRow(ctx, `INSERT INTO turns AS t (session_id, turn_seq, person, created_at,
					entry_keys, redactions, body, body_key, body_size, index_text, chunked, scan_state, repos)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, '', true, $10, $11)
				RETURNING `+turnColumns,
				up.SessionID, up.TurnSeq, person, createdAt, keys, redactions, inline, nullable(key), len(data),
				scanState, c.repos))
			if err != nil {
				return err
			}
		}
		if err := writeChunks(ctx, tx, up.SessionID, up.TurnSeq, createdAt, c, entries); err != nil {
			return err
		}
		if err := adoptObject(ctx, tx, key); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE sessions SET repos = `+addRepos("repos", "$2")+` WHERE id = $1`,
			up.SessionID, c.repos); err != nil {
			return err
		}
		changed = true
		return nil
	})
	return out, changed, err
}

// GetTurn returns a turn of a session.
func (s *Store) GetTurn(ctx context.Context, sessionID string, turnSeq int64) (Turn, error) {
	return scanTurn(s.pool.QueryRow(ctx, `SELECT `+turnColumns+` FROM turns t
		WHERE t.session_id = $1 AND t.turn_seq = $2`, sessionID, turnSeq))
}

// ListTurns returns the turns of a session in order.
func (s *Store) ListTurns(ctx context.Context, sessionID string) ([]Turn, error) {
	return collectTurns(s.pool.Query(ctx, `SELECT `+turnColumns+` FROM turns t
		WHERE t.session_id = $1 ORDER BY t.turn_seq`, sessionID))
}

// TurnFilter selects turns to delete: a session's turns (one of them with
// TurnSeq), or a person's turns created in [Since, Until).
type TurnFilter struct {
	SessionID string
	// TurnSeq selects one turn of the session; 0 selects all.
	TurnSeq int64
	Person  string
	Since   *time.Time
	Until   *time.Time
}

// Deleted counts what a deletion removed and lists the object-storage keys
// to delete after the commit.
type Deleted struct {
	Turns     int64
	Summaries int64
	Keys      []string
}

// DeleteTurns hard-deletes the selected turns in one transaction: the rows
// go, their object keys are queued for deletion, a tombstone records each,
// the summaries of the affected sessions (made from their text) go, and
// turn.deleted tells the owner's workstations. A whole-session deletion
// emits one event without turn_seq.
func (s *Store) DeleteTurns(ctx context.Context, f TurnFilter, deletedBy string) (Deleted, error) {
	var out Deleted
	err := s.tx(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = s.deleteTurns(ctx, tx, f, deletedBy)
		return err
	})
	return out, err
}

func (s *Store) deleteTurns(ctx context.Context, tx pgx.Tx, f TurnFilter, deletedBy string) (Deleted, error) {
	var (
		out   Deleted
		where string
		args  []any
	)
	switch {
	case f.SessionID != "" && f.TurnSeq != 0:
		where, args = `session_id = $1 AND turn_seq = $2`, []any{f.SessionID, f.TurnSeq}
	case f.SessionID != "":
		where, args = `session_id = $1`, []any{f.SessionID}
	case f.Person != "":
		where, args = `person = $1 AND ($2::timestamptz IS NULL OR created_at >= $2)
			AND ($3::timestamptz IS NULL OR created_at < $3)`, []any{f.Person, f.Since, f.Until}
	default:
		return out, errors.New("empty turn filter")
	}
	rows, err := tx.Query(ctx, `DELETE FROM turns WHERE `+where+`
		RETURNING id, session_id, turn_seq, created_at, person, COALESCE(body_key, ''), scan_state = 'hit'`, args...)
	if err != nil {
		return out, err
	}
	type gone struct {
		id, session string
		seq         int64
		createdAt   time.Time
		person, key string
		held        bool
	}
	deleted, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (gone, error) {
		var g gone
		return g, r.Scan(&g.id, &g.session, &g.seq, &g.createdAt, &g.person, &g.key, &g.held)
	})
	if err != nil {
		return out, err
	}
	out.Turns = int64(len(deleted))
	sessions := map[string]string{}
	var (
		ids, owners, chunkSessions []string
		chunkSeqs                  []int64
		chunkTimes                 []time.Time
	)
	for _, g := range deleted {
		ids, owners = append(ids, g.id), append(owners, g.person)
		chunkSessions, chunkSeqs, chunkTimes = append(chunkSessions, g.session), append(chunkSeqs, g.seq),
			append(chunkTimes, g.createdAt)
		sessions[g.session] = g.person
		if g.key != "" {
			out.Keys = append(out.Keys, g.key)
		}
	}
	if len(deleted) > 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO tombstones (id, item_type, owner, deleted_by)
			SELECT id, 'turn', owner, $3 FROM unnest($1::uuid[], $2::text[]) AS d(id, owner)
			ON CONFLICT (id) DO NOTHING`, ids, owners, deletedBy); err != nil {
			return out, err
		}
	}
	if err := queueObjectDeletions(ctx, tx, out.Keys); err != nil {
		return out, err
	}
	if err := deleteChunks(ctx, tx, chunkSessions, chunkSeqs, chunkTimes); err != nil {
		return out, err
	}
	sessionIDs := make([]string, 0, len(sessions))
	for id := range sessions {
		sessionIDs = append(sessionIDs, id)
	}
	if f.SessionID != "" && f.TurnSeq == 0 {
		sessionIDs = []string{f.SessionID}
	}
	tag, err := tx.Exec(ctx, `DELETE FROM summaries WHERE session_id = ANY($1::uuid[])`, sessionIDs)
	if err != nil {
		return out, err
	}
	out.Summaries = tag.RowsAffected()
	// A held turn leaves its owner's inbox.
	heldOwners := map[string]bool{}
	for _, g := range deleted {
		if g.held && !heldOwners[g.person] {
			heldOwners[g.person] = true
			if err := s.inboxEvent(ctx, tx, g.person); err != nil {
				return out, err
			}
		}
	}
	if f.SessionID != "" && f.TurnSeq == 0 {
		person := sessions[f.SessionID]
		if person == "" {
			if err := tx.QueryRow(ctx, `SELECT person FROM sessions WHERE id = $1`, f.SessionID).Scan(&person); err != nil {
				return out, notFound(err)
			}
		}
		_, err := s.insertEvent(ctx, tx, api.Event{Type: api.EventTurnDeleted, SessionID: f.SessionID},
			eventRef{SessionID: f.SessionID, Person: person})
		return out, err
	}
	for _, g := range deleted {
		if _, err := s.insertEvent(ctx, tx, api.Event{Type: api.EventTurnDeleted, SessionID: g.session, TurnSeq: g.seq},
			eventRef{SessionID: g.session, Person: g.person}); err != nil {
			return out, err
		}
	}
	return out, nil
}

// ReleaseTurn lifts the quarantine of a turn and emits turn.released.
func (s *Store) ReleaseTurn(ctx context.Context, sessionID string, turnSeq int64) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		var person, state string
		err := tx.QueryRow(ctx, `SELECT person, scan_state FROM turns WHERE session_id = $1 AND turn_seq = $2 FOR UPDATE`,
			sessionID, turnSeq).Scan(&person, &state)
		if err != nil {
			return notFound(err)
		}
		if state != ScanHit {
			return ErrNotQuarantined
		}
		if _, err := tx.Exec(ctx, `UPDATE turns SET scan_state = 'released', quarantine_rules = '{}', quarantine_findings = '[]'
			WHERE session_id = $1 AND turn_seq = $2`, sessionID, turnSeq); err != nil {
			return err
		}
		if _, err = s.insertEvent(ctx, tx, api.Event{Type: api.EventTurnReleased, SessionID: sessionID, TurnSeq: turnSeq},
			eventRef{SessionID: sessionID, Person: person}); err != nil {
			return err
		}
		return s.inboxEvent(ctx, tx, person)
	})
}

// ClaimScan leases the oldest turn waiting for the server's re-scan, so that
// one replica scans it. It returns false when no turn waits.
func (s *Store) ClaimScan(ctx context.Context, lease time.Duration) (Turn, bool, error) {
	t, err := scanTurn(s.pool.QueryRow(ctx, `UPDATE turns t SET scan_lease = now() + $1::interval,
			scan_attempts = t.scan_attempts + 1
		WHERE (t.session_id, t.turn_seq, t.created_at) IN (
			SELECT session_id, turn_seq, created_at FROM turns
			WHERE scan_state = 'pending' AND (scan_lease IS NULL OR scan_lease < now())
			ORDER BY created_at LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING `+turnColumns, lease))
	if errors.Is(err, ErrNotFound) {
		return Turn{}, false, nil
	}
	return t, err == nil, err
}

// FinishScan records the result of a re-scan of the turn as claimed. A turn
// uploaded again since the claim stays pending for another scan. Hits
// quarantine the turn, delete the session's summary and emit
// turn.quarantined to the owner. It reports whether the turn was
// quarantined.
func (s *Store) FinishScan(ctx context.Context, claimed Turn, rules []string) (bool, error) {
	return s.FinishScanAt(ctx, claimed, rules, nil)
}

// FinishScanAt is FinishScan with findings that say where the scanner
// found what it found.
func (s *Store) FinishScanAt(ctx context.Context, claimed Turn, rules []string, findings []api.ScanFinding) (bool, error) {
	quarantined := false
	err := s.tx(ctx, func(tx pgx.Tx) error {
		state := ScanClean
		if len(rules) > 0 {
			state = ScanHit
		}
		if findings == nil || state != ScanHit {
			findings = []api.ScanFinding{}
		}
		tag, err := tx.Exec(ctx, `UPDATE turns SET scan_state = $4, quarantine_rules = $5, scan_lease = NULL,
				quarantine_findings = $7
			WHERE session_id = $1 AND turn_seq = $2 AND created_at = $3 AND updated_at = $6 AND scan_state = 'pending'`,
			claimed.SessionID, claimed.TurnSeq, claimed.CreatedAt, state, nonNil(rules), claimed.UpdatedAt, findings)
		if err != nil || tag.RowsAffected() == 0 || state != ScanHit {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM summaries WHERE session_id = $1`, claimed.SessionID); err != nil {
			return err
		}
		if err := s.withholdTranscriptAttributes(ctx, tx, claimed.SessionID); err != nil {
			return err
		}
		quarantined = true
		if _, err = s.insertEvent(ctx, tx, api.Event{Type: api.EventTurnQuarantined, SessionID: claimed.SessionID,
			TurnSeq: claimed.TurnSeq}, eventRef{SessionID: claimed.SessionID, Person: claimed.Owner.Person}); err != nil {
			return err
		}
		return s.inboxEvent(ctx, tx, claimed.Owner.Person)
	})
	return quarantined, err
}

// RetryScan puts a claimed turn back after a failed scan, to be claimed
// again after backoff.
func (s *Store) RetryScan(ctx context.Context, claimed Turn, backoff time.Duration) error {
	_, err := s.pool.Exec(ctx, `UPDATE turns SET scan_lease = now() + $4::interval
		WHERE session_id = $1 AND turn_seq = $2 AND created_at = $3`,
		claimed.SessionID, claimed.TurnSeq, claimed.CreatedAt, backoff)
	return err
}

// saveBody stores a turn body through bodies and returns its object key,
// or the body to keep inline when bodies keeps it in the database.
func saveBody(ctx context.Context, bodies Bodies, createdAt time.Time, sessionID string, turnSeq int64,
	data []byte) (string, []byte, error) {
	if bodies == nil {
		return "", data, nil
	}
	key, err := bodies.Save(ctx, createdAt, sessionID, turnSeq, data)
	if err != nil || key != "" {
		return key, nil, err
	}
	return "", data, nil
}

// adoptObject takes the key of an object a turn references now off the
// queue of abandoned uploads.
func adoptObject(ctx context.Context, tx pgx.Tx, key string) error {
	if key == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `DELETE FROM object_deletions WHERE key = $1`, key)
	return err
}

// queueObjectDeletions queues object keys for deletion when the
// transaction commits.
func queueObjectDeletions(ctx context.Context, tx pgx.Tx, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO object_deletions (key) SELECT unnest($1::text[])
		ON CONFLICT (key) DO UPDATE SET not_before = now()`, keys)
	return err
}

// ScheduleObjectDeletion queues an object key for deletion at notBefore,
// outside any transaction. Uploads call it before writing an object, so
// that an object whose row never commits is deleted later.
func (s *Store) ScheduleObjectDeletion(ctx context.Context, key string, notBefore time.Time) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO object_deletions (key, not_before) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET not_before = excluded.not_before`, key, notBefore)
	return err
}

// DueObjectDeletions returns up to limit queued keys whose time has come.
func (s *Store) DueObjectDeletions(ctx context.Context, limit int) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT key FROM object_deletions WHERE not_before <= now()
		ORDER BY not_before LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// ObjectDeleted takes a key off the queue, after its object was deleted or
// when a turn references it after all.
func (s *Store) ObjectDeleted(ctx context.Context, key string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM object_deletions WHERE key = $1`, key)
	return err
}

// ObjectDeletionFailed records a failed deletion and retries it after a
// backoff that grows with the attempts, up to an hour.
func (s *Store) ObjectDeletionFailed(ctx context.Context, key string, cause error) error {
	_, err := s.pool.Exec(ctx, `UPDATE object_deletions SET attempts = attempts + 1, last_error = $2,
		not_before = now() + least(interval '1 minute' * (attempts + 1), interval '1 hour')
		WHERE key = $1`, key, cause.Error())
	return err
}

// ObjectReferenced reports whether a turn references the key.
func (s *Store) ObjectReferenced(ctx context.Context, key string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM turns WHERE body_key = $1)`, key).Scan(&ok)
	return ok, err
}
