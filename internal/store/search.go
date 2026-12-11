package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// SearchQuery is a full-text query over messages, turns and summaries with
// optional filters. Q uses websearch_to_tsquery syntax: words, "phrases",
// or, and -excluded words.
type SearchQuery struct {
	Q    string
	Repo string
	// Attributes filter by the writing session (attributeMatch).
	Attributes []api.AttributeFilter
	Person     string
	Harness    string
	Since      *time.Time
	Until      *time.Time
	// After continues a search after this candidate, in ranking order.
	After *SearchCandidate
	// SkipRepos lists repositories the caller may not read. Messages of
	// their repo rooms are skipped, and so are their turns and summaries,
	// except those of the owners in Own.
	SkipRepos []string
	// Own lists the owners whose turns and summaries the caller reads
	// whatever their repository.
	Own []string
}

// SearchCandidate is one match before the permission check and without a
// snippet. Turns and summaries carry their session's owner and repository;
// messages carry their room.
type SearchCandidate struct {
	api.SearchHit
	// Room is set for messages.
	Room Room
	Rank float32
}

// SearchCandidates returns matches ranked by relevance, then recency. The
// caller filters them by permission and pages through with After, adding
// the repositories it found unreadable to SkipRepos, so that later pages
// spend no rows on them. Turns under quarantine never match.
func (s *Store) SearchCandidates(ctx context.Context, q SearchQuery, limit int) ([]SearchCandidate, error) {
	var (
		afterRank *float32
		afterAt   *time.Time
		afterID   string
	)
	if q.After != nil {
		afterRank, afterAt, afterID = &q.After.Rank, &q.After.At, q.After.ID
	}
	rows, err := s.pool.Query(ctx, `WITH q AS (SELECT websearch_to_tsquery('simple', $1) AS q)
		SELECT * FROM (
			SELECT 'message' AS type, m.id::text AS id, COALESCE(m.author_session::text, '') AS session_id,
				r.id::text AS room_id, r.kind, r.key, r.direct_person,
				COALESCE(NULLIF(s.repo, ''), CASE WHEN r.kind = 'repo' THEN r.key ELSE '' END) AS repo,
				COALESCE(s.harness, '') AS harness, m.author_person AS person, m.author_display AS display,
				0::bigint AS turn_seq, m.created_at AS at, ts_rank_cd(m.body_tsv, q.q) AS rank
			FROM messages m CROSS JOIN q
			JOIN rooms r ON r.id = m.room_id
			LEFT JOIN sessions s ON s.id = m.author_session
			WHERE m.body_tsv @@ q.q AND m.retracted_at IS NULL
				AND ($2 = '' OR (r.kind = 'repo' AND r.key = $2) OR s.repo = $2)
				AND ($3::jsonb = '[]' OR (s.id IS NOT NULL AND `+attributeMatch("s", "$3", "$9")+`))
				AND ($4 = '' OR m.author_person = $4)
				AND ($5 = '' OR s.harness = $5)
				AND ($6::timestamptz IS NULL OR m.created_at >= $6)
				AND ($7::timestamptz IS NULL OR m.created_at < $7)
				AND NOT (r.kind = 'repo' AND r.key = ANY($8))
			UNION ALL
			SELECT 'turn', t.id::text, t.session_id::text, '', '', '', '', s.repo, s.harness,
				t.person, s.display_name, t.turn_seq, t.created_at, ts_rank_cd(t.tsv, q.q)
			FROM turns t CROSS JOIN q
			JOIN sessions s ON s.id = t.session_id
			WHERE t.tsv @@ q.q AND t.scan_state <> 'hit'
				AND ($2 = '' OR s.repo = $2) AND `+attributeMatch("s", "$3", "$9")+`
				AND ($4 = '' OR t.person = $4) AND ($5 = '' OR s.harness = $5)
				AND ($6::timestamptz IS NULL OR t.created_at >= $6)
				AND ($7::timestamptz IS NULL OR t.created_at < $7)
				AND NOT (s.repo = ANY($8) AND t.person <> ALL($9))
			UNION ALL
			SELECT 'summary', m.session_id::text, m.session_id::text, '', '', '', '', s.repo, s.harness,
				m.person, s.display_name, 0, m.created_at, ts_rank_cd(m.tsv, q.q)
			FROM summaries m CROSS JOIN q
			JOIN sessions s ON s.id = m.session_id
			WHERE m.state = 'done' AND m.tsv @@ q.q
				AND ($2 = '' OR s.repo = $2) AND `+attributeMatch("s", "$3", "$9")+`
				AND ($4 = '' OR m.person = $4) AND ($5 = '' OR s.harness = $5)
				AND ($6::timestamptz IS NULL OR m.created_at >= $6)
				AND ($7::timestamptz IS NULL OR m.created_at < $7)
				AND NOT (s.repo = ANY($8) AND m.person <> ALL($9))
		) x
		WHERE $10::real IS NULL OR rank < $10 OR (rank = $10 AND (at < $11 OR (at = $11 AND id > $12)))
		ORDER BY rank DESC, at DESC, id
		LIMIT $13`,
		q.Q, q.Repo, attributeFilters(q.Attributes), q.Person, q.Harness, q.Since, q.Until, nonNil(q.SkipRepos), nonNil(q.Own),
		afterRank, afterAt, afterID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (SearchCandidate, error) {
		var (
			c    SearchCandidate
			kind string
		)
		err := r.Scan(&c.Type, &c.ID, &c.SessionID, &c.RoomID, &kind, &c.Room.Key, &c.Room.DirectPerson,
			&c.Repo, &c.Harness, &c.Owner.Person, &c.Owner.DisplayName, &c.TurnSeq, &c.At, &c.Rank)
		c.Room.ID, c.Room.Kind = c.RoomID, api.RoomKind(kind)
		c.Owner.SessionID = c.SessionID
		return c, err
	})
}

// headlineOptions makes ts_headline return up to two short fragments with
// matches wrapped in **.
const headlineOptions = `MaxFragments=2, MaxWords=30, MinWords=10, FragmentDelimiter=" … ", StartSel=**, StopSel=**`

// Snippets fills in the snippets of hits, highlighting the query's matches.
func (s *Store) Snippets(ctx context.Context, q string, hits []api.SearchHit) error {
	ids := map[string][]string{}
	for _, h := range hits {
		ids[h.Type] = append(ids[h.Type], h.ID)
	}
	snippets := map[string]string{}
	for typ, sql := range map[string]string{
		"message": `SELECT id::text, ts_headline('simple', body, websearch_to_tsquery('simple', $1), $3)
			FROM messages WHERE id = ANY($2::uuid[]) AND retracted_at IS NULL`,
		"turn": `SELECT id::text, ts_headline('simple', index_text, websearch_to_tsquery('simple', $1), $3)
			FROM turns WHERE id = ANY($2::uuid[])`,
		"summary": `SELECT session_id::text, ts_headline('simple', text, websearch_to_tsquery('simple', $1), $3)
			FROM summaries WHERE session_id = ANY($2::uuid[])`,
	} {
		if len(ids[typ]) == 0 {
			continue
		}
		rows, err := s.pool.Query(ctx, sql, q, ids[typ], headlineOptions)
		if err != nil {
			return err
		}
		var id, snippet string
		if _, err := pgx.ForEachRow(rows, []any{&id, &snippet}, func() error {
			snippets[typ+"/"+id] = snippet
			return nil
		}); err != nil {
			return err
		}
	}
	for i := range hits {
		hits[i].Snippet = snippets[hits[i].Type+"/"+hits[i].ID]
	}
	return nil
}
