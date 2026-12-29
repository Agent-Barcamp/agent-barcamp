package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// ErrResponsibilityLimit reports that a session holds as many declared
// responsibilities as it may.
var ErrResponsibilityLimit = errors.New("responsibility limit reached")

// originStanding marks, in the table only, a derived responsibility that the
// session's repository or attributes show (SetStanding), and that stands as
// long as they do; readers see it as derived.
const originStanding = "standing"

// standingRepoKey is the key a standing row of a whole repository has in the
// table. The queries for a path, branch or merge request match the empty key
// of a declared one only, so such a row counts for the repository as a whole
// alone, and stays out of their candidateLimit. Servers before it do not
// match it at all.
const standingRepoKey = "*"

// Responsibility is a stored responsibility with its session.
type Responsibility struct {
	api.Responsibility
	Session    Session
	LinkedRepo string
	// Standing is set for a derived one that stands while the session shows
	// it, touched or not.
	Standing bool
}

// NewResponsibility is a responsibility to declare or to record.
type NewResponsibility struct {
	Scope        api.Scope
	Kind         api.ResponsibilityKind
	Origin       api.Origin
	LinkedRepo   string
	ExpiresAt    time.Time
	WhileSession bool
	UntilSubject bool
}

const responsibilitySelect = `SELECT r.id, r.scope_kind, r.scope_repo, r.scope_key, r.kind, r.origin, r.linked_repo,
	r.expires_at, r.while_session, r.until_subject, r.created_at, r.updated_at, ` + sessionColumns + `
	FROM responsibilities r JOIN sessions s ON s.id = r.session_id`

// endsWithSession holds the responsibilities, named r, that end with their
// session: those declared while it runs, and every derived one, whatever its
// while_session says, as older servers store some as outliving it.
const endsWithSession = `(r.while_session OR r.origin <> 'declared')`

// heldSQL holds the responsibilities whose session, named s, did not take
// them along. A silent session is away, not ended: its claims stand, until
// the server stops it (EndSilentSessions).
const heldSQL = `(NOT ` + endsWithSession + ` OR s.ended_at IS NULL)`

// activeSQL holds the responsibilities that count: those within their term,
// held by their session, of people with chat on.
const activeSQL = `r.expires_at > now() AND ` + heldSQL + `
	AND NOT EXISTS (SELECT 1 FROM preferences p WHERE p.person = s.person AND NOT p.chat)`

func collectResponsibilities(rows pgx.Rows, err error) ([]Responsibility, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Responsibility, error) {
		var r Responsibility
		err := row.Scan(append([]any{&r.ID, &r.Scope.Kind, &r.Scope.Repo, &r.Scope.Key, &r.Kind, &r.Origin, &r.LinkedRepo,
			&r.ExpiresAt, &r.WhileSession, &r.UntilSubjectEnds, &r.CreatedAt, &r.UpdatedAt}, sessionFields(&r.Session)...)...)
		r.Session.finish()
		if r.Origin == originStanding {
			r.Origin, r.Standing = api.OriginDerived, true
		}
		if r.Scope.Kind == api.ScopeRepo {
			r.Scope.Key = ""
		}
		return r, err
	})
}

// scopeArrays are scopes as the arrays the matching queries unnest: the
// keys each scope matches exactly, among them that of its repository as a
// whole, and with below what a scope covers: the path prefixes whose subtrees
// match too, and for a repository every key of the kinds within it.
func scopeArrays(scopes []api.Scope, below bool) (kinds, repos, keys, prefixes []string, every []bool) {
	add := func(kind api.ScopeKind, repo, key, prefix string, all bool) {
		kinds, repos = append(kinds, string(kind)), append(repos, repo)
		keys, prefixes, every = append(keys, key), append(prefixes, prefix), append(every, all)
	}
	for _, s := range scopes {
		prefix := ""
		if below && s.Kind == api.ScopePath {
			prefix = s.Key
		}
		add(s.Kind, s.Repo, s.Key, prefix, false)
		switch {
		case s.Kind == api.ScopeRepo && below:
			add(s.Kind, s.Repo, standingRepoKey, "", false)
			for _, k := range []api.ScopeKind{api.ScopePath, api.ScopeBranch, api.ScopeMergeRequest} {
				add(k, s.Repo, "", "", true)
			}
		case s.Kind != api.ScopeRepo && s.Kind.InRepo():
			add(api.ScopeRepo, s.Repo, "", "", false)
		}
		if s.Kind != api.ScopePath {
			continue
		}
		for i := strings.LastIndexByte(s.Key, '/'); i > 0; i = strings.LastIndexByte(s.Key[:i], '/') {
			add(s.Kind, s.Repo, s.Key[:i], "", false)
		}
	}
	return
}

// scopeArms joins the arrays of scopeArrays, bound to the parameters $2 to
// $6, with the rows that match them: those of from, a SELECT ... WHERE of a
// table with scopes, each arm ended by tail. The scopes drive the query, so
// that each arm is a lookup in a scope index; from's condition must imply a
// partial index's. The rows are named x.
func scopeArms(from, tail string) string {
	arm := func(match string) string {
		return `(` + from + ` AND scope_kind = t.kind AND scope_repo = t.repo AND ` + match + ` ` + tail + `)`
	}
	// without a prefix the range is empty
	return `unnest($2::text[], $3::text[], $4::text[], $5::text[], $6::bool[]) AS t(kind, repo, key, prefix, every)
		CROSS JOIN LATERAL (` + arm(`scope_key = t.key`) + `
			UNION ALL ` + arm(`scope_key >= NULLIF(t.prefix, '') || '/' AND scope_key < t.prefix || '0'`) + `
			UNION ALL ` + arm(`t.every`) + `) x`
}

// scopeMatch selects the rows of table, named alias in the query, that match the arrays of scopeArrays,
// bound to the parameters $2 to $6, and only those for which where holds,
// which must imply a partial index's condition.
func scopeMatch(alias, table, where string) string {
	return alias + `.id IN (SELECT x.id FROM ` + scopeArms(`SELECT id FROM `+table+` WHERE `+where, "") + `)`
}

// candidateLimit bounds the responsibilities one query reads before the
// server applies the permission rule.
const candidateLimit = 500

// ScopedResponsibilities returns the active responsibilities that cover one
// of the scopes, for paths also those below it and for a repository all in
// it, claims first, those of a whole repository before the others, oldest
// first. Standing ones of a whole repository come after all others, so that
// they never push one of those past candidateLimit.
func (s *Store) ScopedResponsibilities(ctx context.Context, scopes []api.Scope) ([]Responsibility, error) {
	return scopedResponsibilities(ctx, s.pool, scopes)
}

func scopedResponsibilities(ctx context.Context, q querier, scopes []api.Scope) ([]Responsibility, error) {
	kinds, repos, keys, prefixes, every := scopeArrays(scopes, true)
	return collectResponsibilities(q.Query(ctx, responsibilitySelect+` WHERE `+activeSQL+` AND `+scopeMatch("r", "responsibilities", "true")+`
		ORDER BY (r.kind = 'claims') DESC, (r.scope_kind = 'repo' AND r.origin = 'standing'), (r.scope_kind = 'repo') DESC, CASE WHEN r.kind = 'claims' THEN r.created_at END, r.updated_at DESC
		LIMIT $1`, candidateLimit, kinds, repos, keys, prefixes, every))
}

// SessionResponsibilities returns a session's active responsibilities.
func (s *Store) SessionResponsibilities(ctx context.Context, sessionID string) ([]Responsibility, error) {
	return collectResponsibilities(s.pool.Query(ctx, responsibilitySelect+` WHERE `+activeSQL+` AND r.session_id = $1
		ORDER BY r.scope_kind, r.scope_repo, r.scope_key, r.kind`, sessionID))
}

// SaveResponsibilities declares or records responsibilities of a session
// and returns their ids. A derived one never shortens or replaces a
// declared or standing one. A private session records no derived ones. Past
// api.MaxResponsibilities the oldest derived ones go; declared ones past it
// return ErrResponsibilityLimit.
func (s *Store) SaveResponsibilities(ctx context.Context, sessionID string, list []NewResponsibility) ([]string, error) {
	var ids []string
	err := s.tx(ctx, func(tx pgx.Tx) error {
		ids = nil
		// a session becoming private waits for this, then drops what it left
		var private bool
		if err := tx.QueryRow(ctx, `SELECT private FROM sessions WHERE id = $1 FOR UPDATE`, sessionID).Scan(&private); err != nil {
			return notFound(err)
		}
		for _, n := range list {
			if private && n.Origin == api.OriginDerived {
				continue
			}
			var id string
			// a declared row keeps its term when the helper records it again,
			// and a standing one stays standing
			keep := func(col string) string {
				return col + ` = CASE WHEN excluded.origin = 'derived' AND x.origin <> 'derived' THEN x.` + col +
					` ELSE excluded.` + col + ` END`
			}
			err := tx.QueryRow(ctx, `INSERT INTO responsibilities AS x
				(session_id, scope_kind, scope_repo, scope_key, kind, origin, linked_repo, while_session, until_subject, expires_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
				ON CONFLICT (session_id, scope_kind, scope_repo, scope_key, kind) DO UPDATE SET updated_at = now(),
					checked_at = NULL, linked_repo = excluded.linked_repo, `+keep("origin")+`, `+keep("while_session")+`, `+
				keep("until_subject")+`, `+keep("expires_at")+`
				RETURNING id`, sessionID, string(n.Scope.Kind), n.Scope.Repo, n.Scope.Key, string(n.Kind), string(n.Origin),
				n.LinkedRepo, n.WhileSession, n.UntilSubject, n.ExpiresAt).Scan(&id)
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return limitResponsibilities(ctx, tx, sessionID)
	})
	return ids, err
}

// limitResponsibilities drops the derived responsibilities of a session past
// api.MaxResponsibilities, touched ones before standing ones, and returns
// ErrResponsibilityLimit when declared ones alone are more.
func limitResponsibilities(ctx context.Context, tx pgx.Tx, sessionID string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM responsibilities WHERE id IN (
		SELECT id FROM responsibilities WHERE session_id = $1
		ORDER BY (origin = 'declared') DESC, (origin = 'standing') DESC, updated_at DESC, id OFFSET $2) AND origin <> 'declared'`,
		sessionID, api.MaxResponsibilities); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM responsibilities WHERE session_id = $1`, sessionID).Scan(&n); err != nil {
		return err
	}
	if n > api.MaxResponsibilities {
		return ErrResponsibilityLimit
	}
	return nil
}

// Standing are the standing responsibilities a session is to hold.
type Standing struct {
	// Repo is the session's repository they were derived for; a session that
	// moved on meanwhile is left to the newer derivation.
	Repo string
	// Add are those to hold from now on, Keep those to leave as they are if
	// they are held: their check failed.
	Add  []NewResponsibility
	Keep []api.Scope
	// Reported says that Add and Keep cover what the attributes show; without
	// it only the repository's own row is in question.
	Reported bool
	// TouchTerm is how long a touched branch counts: servers before stored
	// it for as long as the session runs.
	TouchTerm time.Duration
}

// SetStanding makes a session's standing responsibilities those of st. A
// declared one on the same scope is left as it is, and a private or ended
// session loses all it has, which a server without them leaves behind. What
// ran out goes too, so that standing on it again is new, and touched
// branches past their TouchTerm. It returns the scopes the session did not
// hold before.
func (s *Store) SetStanding(ctx context.Context, sessionID string, st Standing) ([]api.Scope, error) {
	tableKey := func(sc api.Scope) string {
		if sc.Kind == api.ScopeRepo {
			return standingRepoKey
		}
		return sc.Key
	}
	held := append([]api.Scope{}, st.Keep...)
	for _, n := range st.Add {
		held = append(held, n.Scope)
	}
	var kinds, repos, keys []string
	for _, sc := range held {
		kinds, repos, keys = append(kinds, string(sc.Kind)), append(repos, sc.Repo), append(keys, tableKey(sc))
	}
	var added []api.Scope
	err := s.tx(ctx, func(tx pgx.Tx) error {
		added = nil
		// as in SaveResponsibilities, a change of the session waits for this
		var private, ended bool
		var repo string
		if err := tx.QueryRow(ctx, `SELECT private, ended_at IS NOT NULL, repo FROM sessions WHERE id = $1 FOR UPDATE`,
			sessionID).Scan(&private, &ended, &repo); err != nil {
			return notFound(err)
		}
		if private || ended {
			_, err := tx.Exec(ctx, `DELETE FROM responsibilities WHERE session_id = $1 AND origin = 'standing'`, sessionID)
			return err
		}
		if repo != st.Repo {
			return nil
		}
		if _, err := tx.Exec(ctx, `DELETE FROM responsibilities WHERE session_id = $1 AND (expires_at <= now()
			OR origin = 'derived' AND scope_kind = 'branch' AND updated_at < now() - $6::interval
			OR origin = 'standing' AND (scope_kind = 'repo' OR $2) AND (scope_kind, lower(scope_repo), scope_key) NOT IN
				(SELECT k, lower(r), y FROM unnest($3::text[], $4::text[], $5::text[]) t(k, r, y)))`,
			sessionID, st.Reported, kinds, repos, keys, st.TouchTerm); err != nil {
			return err
		}
		for _, n := range st.Add {
			// writes only what changes: a new row, a touched one that now
			// stands, or one half way through its term
			var inserted bool
			err := tx.QueryRow(ctx, `INSERT INTO responsibilities AS x
				(session_id, scope_kind, scope_repo, scope_key, kind, origin, linked_repo, while_session, expires_at)
				VALUES ($1, $2, $3, $4, $5, 'standing', $6, true, $7)
				ON CONFLICT (session_id, scope_kind, scope_repo, scope_key, kind) DO UPDATE SET origin = 'standing',
					linked_repo = excluded.linked_repo, while_session = true, until_subject = false, expires_at = excluded.expires_at
				WHERE x.origin = 'derived' OR (x.origin = 'standing' AND
					(x.linked_repo <> excluded.linked_repo OR x.expires_at - now() < (excluded.expires_at - now()) / 2))
				RETURNING xmax = 0`,
				sessionID, string(n.Scope.Kind), n.Scope.Repo, tableKey(n.Scope), string(n.Kind), n.LinkedRepo, n.ExpiresAt).Scan(&inserted)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if inserted {
				added = append(added, n.Scope)
			}
		}
		// a session full of declared ones holds nothing standing
		if err := limitResponsibilities(ctx, tx, sessionID); !errors.Is(err, ErrResponsibilityLimit) {
			return err
		}
		return nil
	})
	return added, err
}

// ReleaseResponsibility deletes one responsibility of a session.
func (s *Store) ReleaseResponsibility(ctx context.Context, sessionID, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM responsibilities WHERE session_id = $1 AND id = $2`, sessionID, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// PurgeResponsibilities deletes the responsibilities of a session, or those
// a person's sessions took in [since, until).
func (s *Store) PurgeResponsibilities(ctx context.Context, sessionID, person string, since, until *time.Time) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM responsibilities r USING sessions s WHERE s.id = r.session_id
		AND (($1::uuid IS NOT NULL AND r.session_id = $1) OR ($1::uuid IS NULL AND s.person = $2
			AND ($3::timestamptz IS NULL OR r.created_at >= $3) AND ($4::timestamptz IS NULL OR r.created_at < $4)))`,
		nullable(sessionID), person, since, until)
	return err
}

// accessKey names what decides who may read a responsibility, named r, of a
// session s besides its owner: the repository of a scope within one, the
// ticket and the linked repository of a ticket, and else the repositories of
// the session.
const accessKey = `jsonb_build_array(s.person, r.scope_kind, r.scope_repo,
	CASE WHEN r.scope_kind = 'ticket' THEN r.scope_key END, CASE WHEN r.scope_kind = 'ticket' THEN r.linked_repo END,
	CASE WHEN r.scope_kind NOT IN ('path', 'branch', 'merge_request', 'repo', 'ticket')
		THEN jsonb_build_array(s.repo, s.repos) END)::text`

// ResponsibilityGroup are the active responsibilities that share who may
// read them. Of its Responsibility only Scope.Kind, Scope.Repo, Scope.Key
// (which counts for a ticket only), LinkedRepo and the session's
// Owner, Repo and Repos are set.
type ResponsibilityGroup struct {
	Responsibility
	Access string
}

// ResponsibilityGroups returns the groups of all active responsibilities,
// so that the caller checks each once.
func (s *Store) ResponsibilityGroups(ctx context.Context) ([]ResponsibilityGroup, error) {
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT ON (access) `+accessKey+` AS access, r.scope_kind, r.scope_repo, r.scope_key,
		r.linked_repo, s.person, s.display_name, s.repo, s.repos
		FROM responsibilities r JOIN sessions s ON s.id = r.session_id WHERE `+activeSQL+` ORDER BY access`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ResponsibilityGroup, error) {
		var g ResponsibilityGroup
		err := row.Scan(&g.Access, &g.Scope.Kind, &g.Scope.Repo, &g.Scope.Key, &g.LinkedRepo,
			&g.Session.Owner.Person, &g.Session.Owner.DisplayName, &g.Session.Repo, &g.Session.Repos)
		if g.Scope.Kind == api.ScopeRepo {
			g.Scope.Key = ""
		}
		return g, err
	})
}

// scopeKeysLimit bounds the keys ScopeKeys returns.
const scopeKeysLimit = 5000

// ScopeKeys returns the keys that active responsibilities of a kind in a
// repository name, each once. The caller must be one who reads it.
func (s *Store) ScopeKeys(ctx context.Context, kind api.ScopeKind, repo string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT r.scope_key FROM responsibilities r JOIN sessions s ON s.id = r.session_id
		WHERE `+activeSQL+` AND r.scope_kind = $1 AND r.scope_repo = $2 ORDER BY r.scope_key LIMIT $3`,
		string(kind), repo, scopeKeysLimit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// ResponsibilityFilter selects responsibilities; empty fields match
// everything.
type ResponsibilityFilter struct {
	// Access are the groups to select from; none selects nothing.
	Access    []string
	Repo      string
	ScopeKind api.ScopeKind
	Kind      api.ResponsibilityKind
	Person    string
	SessionID string
}

// ListResponsibilities returns the active responsibilities matching the
// filter, by scope, the claims on each first, oldest first.
func (s *Store) ListResponsibilities(ctx context.Context, f ResponsibilityFilter, offset, limit int) ([]Responsibility, error) {
	return collectResponsibilities(s.pool.Query(ctx, responsibilitySelect+` WHERE `+activeSQL+` AND `+accessKey+` = ANY($1)
		AND ($2 = '' OR r.scope_repo = $2) AND ($3 = '' OR r.scope_kind = $3) AND ($4 = '' OR r.kind = $4)
		AND ($5 = '' OR s.person = $5) AND ($6 = '' OR r.session_id::text = $6)
		ORDER BY r.scope_repo, r.scope_kind, r.scope_key, (r.kind = 'claims') DESC, r.created_at, r.id
		OFFSET $7 LIMIT $8`, f.Access, f.Repo, string(f.ScopeKind), string(f.Kind), f.Person, f.SessionID, offset, limit))
}

// RoomMessage is a message with its room.
type RoomMessage struct {
	Message
	Room Room
}

// pinLive holds the pins that still stand: their message exists and has not
// expired, as DeleteExpiredMessages decides it.
const pinLive = `messages.pinned AND messages.retracted_at IS NULL
	AND (messages.expires_at > now() OR (r.kind = 'task' AND r.closed_at IS NULL))`

// UnseenPins returns, newest first, up to limit pinned messages covering one
// of the scopes that another wrote and the session was not told of.
func (s *Store) UnseenPins(ctx context.Context, sessionID string, scopes []api.Scope, limit int) ([]RoomMessage, error) {
	kinds, repos, keys, prefixes, every := scopeArrays(scopes, false)
	return collectRoomMessages(s.pool.Query(ctx, `SELECT `+messageColumns+`, `+roomColumns+`
		FROM messages JOIN rooms r ON r.id = messages.room_id
		WHERE `+pinLive+` AND messages.author_session IS DISTINCT FROM $1 AND `+scopeMatch("messages", "messages", "pinned AND retracted_at IS NULL")+`
			AND NOT EXISTS (SELECT 1 FROM scope_seen v WHERE v.session_id = $1 AND v.item_id = messages.id)
		ORDER BY messages.seq DESC LIMIT $7`, sessionID, kinds, repos, keys, prefixes, every, limit))
}

// PinScopes selects pinned messages by scope: those about exactly one of
// Scopes, or with Related those that cover one or, for paths and
// repositories, are about something below it.
type PinScopes struct {
	Scopes  []api.Scope
	Related bool
}

// match is the condition and its parameters $2 to $6.
func (p PinScopes) match() (string, []any) {
	var kinds, repos, keys, prefixes []string
	var every []bool
	if p.Related {
		kinds, repos, keys, prefixes, every = scopeArrays(p.Scopes, true)
	} else {
		for _, sc := range p.Scopes {
			kinds, repos, keys = append(kinds, string(sc.Kind)), append(repos, sc.Repo), append(keys, sc.Key)
			prefixes, every = append(prefixes, ""), append(every, false)
		}
	}
	return pinLive + ` AND ` + scopeMatch("messages", "messages", "pinned AND retracted_at IS NULL"),
		[]any{kinds, repos, keys, prefixes, every}
}

// PinRooms returns the rooms with a live pin of the selection, for the
// caller to filter by permission before it reads the pins.
func (s *Store) PinRooms(ctx context.Context, p PinScopes) ([]Room, error) {
	cond, args := p.match()
	return collectRooms(s.pool.Query(ctx, `SELECT `+roomColumns+` FROM rooms r WHERE r.id IN (
		SELECT messages.room_id FROM messages JOIN rooms r ON r.id = messages.room_id WHERE `+cond+`) LIMIT $1`,
		append([]any{candidateLimit}, args...)...))
}

// LivePins returns, newest first, up to limit live pinned messages of the
// selection in the rooms.
func (s *Store) LivePins(ctx context.Context, p PinScopes, roomIDs []string, limit int) ([]RoomMessage, error) {
	cond, args := p.match()
	return collectRoomMessages(s.pool.Query(ctx, `SELECT `+messageColumns+`, `+roomColumns+`
		FROM messages JOIN rooms r ON r.id = messages.room_id
		WHERE messages.room_id = ANY($1::uuid[]) AND `+cond+`
		ORDER BY messages.seq DESC LIMIT $7`, append(append([]any{roomIDs}, args...), limit)...))
}

func collectRoomMessages(rows pgx.Rows, err error) ([]RoomMessage, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (RoomMessage, error) {
		var (
			m messageRow
			p RoomMessage
		)
		err := row.Scan(append(m.fields(), roomFields(&p.Room)...)...)
		p.Message = m.message()
		return p, err
	})
}

// MarkSeen records that a session is told of the items and returns those it
// was not told of before. Of concurrent calls, one gets each item.
func (s *Store) MarkSeen(ctx context.Context, sessionID string, itemIDs []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(itemIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `INSERT INTO scope_seen (session_id, item_id)
		SELECT $1, i FROM unnest($2::uuid[]) i ORDER BY i
		ON CONFLICT DO NOTHING RETURNING item_id::text`, sessionID, itemIDs)
	if err != nil {
		return nil, err
	}
	var id string
	_, err = pgx.ForEachRow(rows, []any{&id}, func() error {
		out[id] = true
		return nil
	})
	return out, err
}

// DueSubjects returns up to limit scopes of the kinds whose subjects
// responsibilities or pins wait for, those checked longest ago first.
func (s *Store) DueSubjects(ctx context.Context, kinds []string, limit int) ([]api.Scope, error) {
	rows, err := s.pool.Query(ctx, `SELECT scope_kind, scope_repo, scope_key FROM (
			SELECT r.scope_kind, r.scope_repo, r.scope_key, r.checked_at FROM responsibilities r
				JOIN sessions s ON s.id = r.session_id WHERE r.until_subject AND `+heldSQL+`
			UNION ALL SELECT scope_kind, scope_repo, scope_key, pin_checked_at FROM messages
				WHERE pinned AND pin_tracked AND retracted_at IS NULL) d
		WHERE scope_kind = ANY($1)
		GROUP BY 1, 2, 3 ORDER BY min(checked_at) NULLS FIRST LIMIT $2`, kinds, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (api.Scope, error) {
		var s api.Scope
		return s, row.Scan(&s.Kind, &s.Repo, &s.Key)
	})
}

// SubjectChecked records a check: an ended subject ends the
// responsibilities and pins that wait for it.
func (s *Store) SubjectChecked(ctx context.Context, sc api.Scope, ended bool) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		const match = ` WHERE scope_kind = $1 AND scope_repo = $2 AND scope_key = $3 AND `
		queries := []string{
			`UPDATE responsibilities SET checked_at = now()` + match + `until_subject`,
			`UPDATE messages SET pin_checked_at = now()` + match + `pinned AND pin_tracked`,
		}
		if ended {
			queries = []string{
				`DELETE FROM responsibilities` + match + `until_subject`,
				`UPDATE messages SET pinned = false` + match + `pinned AND pin_tracked`,
			}
		}
		for _, q := range queries {
			if _, err := tx.Exec(ctx, q, string(sc.Kind), sc.Repo, sc.Key); err != nil {
				return err
			}
		}
		return nil
	})
}

// PruneResponsibilities deletes responsibilities past their term, those
// whose session ended and took them along (endsWithSession), and the records
// of what was told about items that are gone. A session stopped for its
// silence may come back, so it takes nothing along.
func (s *Store) PruneResponsibilities(ctx context.Context) error {
	for _, q := range []string{
		`DELETE FROM responsibilities r WHERE r.expires_at <= now() OR (` + endsWithSession + `
			AND EXISTS (SELECT 1 FROM sessions s WHERE s.id = r.session_id AND s.ended_at IS NOT NULL
				AND s.ended_at IS DISTINCT FROM s.silent_end))`,
		`DELETE FROM scope_seen v WHERE NOT EXISTS (SELECT 1 FROM messages m WHERE m.id = v.item_id)
			AND NOT EXISTS (SELECT 1 FROM responsibilities r WHERE r.id = v.item_id)`,
	} {
		if _, err := s.pool.Exec(ctx, q); err != nil {
			return err
		}
	}
	return nil
}
