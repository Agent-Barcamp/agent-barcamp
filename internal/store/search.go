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
	Q       string
	Repo    string
	Ticket  string
	Person  string
	Harness string
	Since   *time.Time
	Until   *time.Time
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
// caller filters them by permission and pages through with offset. Turns
// under quarantine never match.
func (s *Store) SearchCandidates(ctx context.Context, q SearchQuery, offset, limit int) ([]SearchCandidate, error) {
	rows, err := s.pool.Query(ctx, `WITH q AS (SELECT websearch_to_tsquery('simple', $1) AS q)
		SELECT * FROM (
			SELECT 'message' AS type, m.id::text AS id, COALESCE(m.author_session::text, '') AS session_id,
				r.id::text AS room_id, r.kind, r.key, r.direct_person,
				COALESCE(NULLIF(s.repo, ''), CASE WHEN r.kind = 'repo' THEN r.key ELSE '' END) AS repo,
				COALESCE(NULLIF(s.ticket, ''), CASE WHEN r.kind = 'task' THEN r.key ELSE '' END) AS ticket,
				COALESCE(s.harness, '') AS harness, m.author_person AS person, m.author_display AS display,
				0::bigint AS turn_seq, m.created_at AS at, ts_rank_cd(m.body_tsv, q.q) AS rank
			FROM messages m CROSS JOIN q
			JOIN rooms r ON r.id = m.room_id
			LEFT JOIN sessions s ON s.id = m.author_session
			WHERE m.body_tsv @@ q.q AND m.retracted_at IS NULL
				AND ($2 = '' OR (r.kind = 'repo' AND r.key = $2) OR s.repo = $2)
				AND ($3 = '' OR (r.kind = 'task' AND r.key = $3) OR s.ticket = $3)
				AND ($4 = '' OR m.author_person = $4)
				AND ($5 = '' OR s.harness = $5)
				AND ($6::timestamptz IS NULL OR m.created_at >= $6)
				AND ($7::timestamptz IS NULL OR m.created_at < $7)
			UNION ALL
			SELECT 'turn', t.id::text, t.session_id::text, '', '', '', '', s.repo, s.ticket, s.harness,
				t.person, s.display_name, t.turn_seq, t.created_at, ts_rank_cd(t.tsv, q.q)
			FROM turns t CROSS JOIN q
			JOIN sessions s ON s.id = t.session_id
			WHERE t.tsv @@ q.q AND t.scan_state <> 'hit'
				AND ($2 = '' OR s.repo = $2) AND ($3 = '' OR s.ticket = $3)
				AND ($4 = '' OR t.person = $4) AND ($5 = '' OR s.harness = $5)
				AND ($6::timestamptz IS NULL OR t.created_at >= $6)
				AND ($7::timestamptz IS NULL OR t.created_at < $7)
			UNION ALL
			SELECT 'summary', m.session_id::text, m.session_id::text, '', '', '', '', s.repo, s.ticket, s.harness,
				m.person, s.display_name, 0, m.created_at, ts_rank_cd(m.tsv, q.q)
			FROM summaries m CROSS JOIN q
			JOIN sessions s ON s.id = m.session_id
			WHERE m.state = 'done' AND m.tsv @@ q.q
				AND ($2 = '' OR s.repo = $2) AND ($3 = '' OR s.ticket = $3)
				AND ($4 = '' OR m.person = $4) AND ($5 = '' OR s.harness = $5)
				AND ($6::timestamptz IS NULL OR m.created_at >= $6)
				AND ($7::timestamptz IS NULL OR m.created_at < $7)
		) x
		ORDER BY rank DESC, at DESC, id
		OFFSET $8 LIMIT $9`,
		q.Q, q.Repo, q.Ticket, q.Person, q.Harness, q.Since, q.Until, offset, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (SearchCandidate, error) {
		var (
			c    SearchCandidate
			kind string
		)
		err := r.Scan(&c.Type, &c.ID, &c.SessionID, &c.RoomID, &kind, &c.Room.Key, &c.Room.DirectPerson,
			&c.Repo, &c.Ticket, &c.Harness, &c.Owner.Person, &c.Owner.DisplayName, &c.TurnSeq, &c.At, &c.Rank)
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
