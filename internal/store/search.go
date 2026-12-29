package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/textsearch"
)

// Ranking of search.
const (
	// searchCap is how many of the newest matches of each kind (messages,
	// chunks, turns not chunked yet, summaries) are ranked, so that the
	// cost of a search does not grow with the number of matches.
	searchCap = 1000
	// rankNorm is ts_rank_cd's normalization: divide by 1 + the log of
	// the document's length, so that long tool output does not win on
	// term counts alone.
	rankNorm = 1
	// rrfK is the constant of reciprocal rank fusion.
	rrfK = 60
	// SnippetRunes is the length of a snippet.
	SnippetRunes = 280
)

// Weights of ts_rank_cd as {D, C, B, A}. Chunks weigh their context (A)
// above prompts and assistant text (B), tool calls (C) and tool output
// (D). Messages and summaries carry no weights, which reads as D: they
// rank like prose.
const (
	chunkWeights = `'{0.1, 0.2, 0.4, 1.0}'::real[]`
	proseWeights = `'{0.4, 0.2, 0.4, 1.0}'::real[]`
	// turnWeights rank turns that are not chunked yet, whose text mixes
	// prose and tool output.
	turnWeights = `'{0.2, 0.2, 0.4, 1.0}'::real[]`
)

// SearchQuery is a full-text query over messages, turns and summaries with
// optional filters.
type SearchQuery struct {
	// TSQuery is the query as to_tsquery text (textsearch.Query.TSQuery).
	TSQuery string
	// Clauses are the to_tsquery texts of the query's clauses
	// (textsearch.Query.Clauses): items holding more of them rank first.
	Clauses []string
	// Phrase is the query as one phrase (textsearch.Query.Phrase), "" for
	// none: items holding it rank first.
	Phrase string
	// Fragments are identifier fragments that the trigram index looks for
	// in chunks, when it is enabled (textsearch.Query.Fragments), and
	// FragmentClauses says which clauses hold one of them.
	Fragments       []string
	FragmentClauses []bool
	Repo            string
	// Attributes filter by the writing session (attributeMatch).
	Attributes []api.AttributeFilter
	Person     string
	Harness    string
	Since      *time.Time
	Until      *time.Time
	// After continues a search after this candidate, in ranking order.
	After *SearchCandidate
	// SkipRepos lists repositories the caller may not read. Messages of
	// their repo rooms are skipped, and so are the turns that touched any
	// of them and the summaries made from such turns, except those of the
	// owners in Own.
	SkipRepos []string
	// Own lists the owners whose turns and summaries the caller reads
	// whatever their repository.
	Own []string
	// ProseOnly matches turns by what people and agents wrote in them, not
	// by their context, tool calls or tool output. Turns not chunked yet,
	// whose text mixes these, do not match.
	ProseOnly bool
	// Room keeps the messages of a room and the turns and summaries of
	// the sessions that joined it.
	Room string
}

// SearchCandidate is one match before the permission check and without a
// snippet. Turns and summaries carry their session's owner and repository
// and their own repositories; messages carry their room.
type SearchCandidate struct {
	api.SearchHit
	// Key is unique among candidates: the chunk id of a chunk, otherwise
	// the item's id.
	Key string
	// Room is set for messages.
	Room Room
	// Unscoped is set for a summary made from a turn that touched no
	// repository.
	Unscoped bool
	Rank     float64
}

// Ranking bands of the final score: how the item matched, how many clauses
// it holds, how many its own text holds, and whether it is a message, each
// band above the next; the rank, squeezed into [0, 1), comes last.
const (
	tierBand    = 1e6
	matchedBand = 1e4
	bodyBand    = 1e2
	messageBand = 1
)

// searchColumns are the columns every leg of a search returns.
const searchColumns = `type, key, id, session_id, room_id, kind, room_key, direct_person, repo, repos, unscoped,
	harness, person, display, turn_seq, at`

// sessionFilters are the conditions on a session's items, each " AND ..."
// and only for the filters set, so that the planner estimates and prunes
// from the statement itself. p is the alias of the table that holds the
// item's person, t of the one that holds its created_at and repos, and the
// session is s.
func sessionFilters(p, t string, q SearchQuery) string {
	var f string
	if q.Repo != "" {
		f += " AND @repo = ANY(" + t + ".repos)"
	}
	if len(q.Attributes) > 0 {
		f += " AND " + attributeMatch("s", "@attributes", "@own")
	}
	if q.Person != "" {
		f += " AND " + p + ".person = @person"
	}
	if q.Harness != "" {
		f += " AND s.harness = @harness"
	}
	if q.Room != "" {
		f += " AND EXISTS (SELECT 1 FROM memberships mb WHERE mb.room_id = @room::uuid AND mb.session_id = s.id)"
	}
	if len(q.SkipRepos) > 0 {
		f += " AND NOT (" + t + ".repos && @skip AND " + p + ".person <> ALL(@own))"
	}
	return f + timeFilters(t, q)
}

// messageFilters are the conditions on messages like sessionFilters: by
// their repo room or writing session, and without the repo rooms skipped.
func messageFilters(q SearchQuery) string {
	var f string
	if q.Repo != "" {
		f += " AND ((r.kind = 'repo' AND r.key = @repo) OR s.repo = @repo)"
	}
	if len(q.Attributes) > 0 {
		f += " AND s.id IS NOT NULL AND " + attributeMatch("s", "@attributes", "@own")
	}
	if q.Person != "" {
		f += " AND m.author_person = @person"
	}
	if q.Harness != "" {
		f += " AND s.harness = @harness"
	}
	if q.Room != "" {
		f += " AND m.room_id = @room::uuid"
	}
	if len(q.SkipRepos) > 0 {
		f += " AND NOT (r.kind = 'repo' AND r.key = ANY(@skip))"
	}
	return f + timeFilters("m", q)
}

// timeFilters bound created_at only when asked, so that the planner
// prunes partitions from the statement itself.
func timeFilters(t string, q SearchQuery) string {
	var f string
	if q.Since != nil {
		f += " AND " + t + ".created_at >= @since"
	}
	if q.Until != nil {
		f += " AND " + t + ".created_at < @until"
	}
	return f
}

// chunkLeg selects the searchCap newest matching chunks, then drops those
// of quarantined turns; match is the condition on c, extra the columns
// besides searchColumns. Turns are joined only to the capped chunks:
// joined before, the planner misjudges how many rows the join keeps.
func chunkLeg(q SearchQuery, match, extra string) string {
	return `SELECT 'turn' AS type,
			c.session_id::text || '/' || c.turn_seq || '/' || c.part ||
				CASE WHEN c.part_byte > 0 THEN '@' || c.part_byte ELSE '' END AS key,
			t.id::text AS id, c.session_id::text AS session_id, '' AS room_id, '' AS kind, '' AS room_key,
			'' AS direct_person, c.repo, c.repos, false AS unscoped, c.harness, c.person, c.display, c.turn_seq,
			c.created_at AS at, ` + extra + `
		FROM (SELECT c.*, s.repo, s.harness, s.person, s.display_name AS display
			FROM turn_chunks c JOIN sessions s ON s.id = c.session_id
			WHERE ` + match + sessionFilters("s", "c", q) + `
			ORDER BY c.created_at DESC LIMIT @cap) c
		JOIN turns t ON t.session_id = c.session_id AND t.turn_seq = c.turn_seq AND t.created_at = c.created_at
		WHERE t.scan_state <> 'hit'`
}

// ftsLegs select the full-text matches of each kind, newest first, at
// most searchCap each, with their tsvector and which weights rank them.
func ftsLegs(q SearchQuery) string {
	chunks := chunkLeg(q, `c.tsv @@ to_tsquery('simple', @tsquery)`, `c.tsv, 1 AS weights`)
	unchunked := "NOT t.chunked"
	if q.ProseOnly {
		// the first condition is the one the index serves
		chunks = chunkLeg(q, `c.tsv @@ to_tsquery('simple', @tsquery)
				AND ts_filter(c.tsv, '{b}') @@ to_tsquery('simple', @tsquery)`, `ts_filter(c.tsv, '{b}') AS tsv, 1 AS weights`)
		unchunked = "false"
	}
	return `(SELECT 'message' AS type, m.id::text AS key, m.id::text AS id,
			COALESCE(m.author_session::text, '') AS session_id, r.id::text AS room_id, r.kind, r.key AS room_key,
			r.direct_person, COALESCE(NULLIF(s.repo, ''), CASE WHEN r.kind = 'repo' THEN r.key ELSE '' END) AS repo,
			'{}'::text[] AS repos, false AS unscoped, COALESCE(s.harness, '') AS harness, m.author_person AS person, m.author_display AS display,
			0::bigint AS turn_seq, m.created_at AS at, m.body_tsv || COALESCE(m.terms_tsv, ''::tsvector) AS tsv,
			2 AS weights
		FROM messages m
		JOIN rooms r ON r.id = m.room_id
		LEFT JOIN sessions s ON s.id = m.author_session
		WHERE (m.body_tsv || COALESCE(m.terms_tsv, ''::tsvector)) @@ to_tsquery('simple', @tsquery) AND m.retracted_at IS NULL
			` + messageFilters(q) + `
		ORDER BY m.created_at DESC LIMIT @cap)
	UNION ALL
	(` + chunks + `)
	UNION ALL
	(SELECT 'turn', t.id::text, t.id::text, t.session_id::text, '', '', '', '', s.repo, t.repos, false, s.harness,
			t.person, s.display_name, t.turn_seq, t.created_at, t.tsv, 3
		FROM turns t
		JOIN sessions s ON s.id = t.session_id
		WHERE ` + unchunked + ` AND t.tsv @@ to_tsquery('simple', @tsquery) AND t.scan_state <> 'hit'` + sessionFilters("t", "t", q) + `
		ORDER BY t.created_at DESC LIMIT @cap)
	UNION ALL
	(SELECT 'summary', m.session_id::text, m.session_id::text, m.session_id::text, '', '', '', '', s.repo,
			m.repos, m.unscoped, s.harness, m.person, s.display_name, 0, m.created_at, m.tsv || COALESCE(m.terms_tsv, ''::tsvector), 2
		FROM summaries m
		JOIN sessions s ON s.id = m.session_id
		WHERE m.state = 'done' AND (m.tsv || COALESCE(m.terms_tsv, ''::tsvector)) @@ to_tsquery('simple', @tsquery)` + sessionFilters("m", "m", q) + `
		ORDER BY m.created_at DESC LIMIT @cap)`
}

// matchColumns say how an item of alias a matched: how many clauses its
// text holds (matched), how many its own text holds (body: a chunk's
// context, weight A, is the turn's prompt and session, which every chunk
// of the turn shares), and whether it holds the phrase. frag is a
// condition that counts a clause as held although the text lacks it.
func matchColumns(a, frag string) string {
	return `(SELECT count(*) FROM unnest(q.clauses, @frag::bool[]) k(c, f) WHERE ` + frag + ` OR ` + a + `.tsv @@ k.c) AS matched,
		(SELECT count(*) FROM unnest(q.clauses, @frag::bool[]) k(c, f)
			WHERE ` + frag + ` OR ts_filter(` + a + `.tsv, '{b,c,d}') @@ k.c) AS body,
		COALESCE(` + a + `.tsv @@ q.phrase, false) AS phrase`
}

// searchSQL ranks the capped matches. Items holding the query as a phrase
// come first, then those holding every clause, then the others by how
// many clauses they hold; within that, items whose own text holds more
// clauses, so that the chunk where the words occur together wins over one
// that repeats one of them. Ties are broken by ts_rank_cd, which counts
// double for messages: short messages are written for others to read
// and would lose on volume to long turns.
//
// With trigram, the full-text ranking is fused by reciprocal rank fusion
// with the ranking of chunks whose identifiers contain all fragments: by
// how many fragments are whole parts of an identifier, then recency. Each
// fragment is its own LIKE, which the trigram index serves; such a chunk
// holds the clauses of the fragments.
func searchSQL(q SearchQuery, trigram bool) string {
	rank := `ts_rank_cd(CASE x.weights WHEN 1 THEN ` + chunkWeights + ` WHEN 2 THEN ` + proseWeights + ` ELSE ` +
		turnWeights + ` END, x.tsv, q.q, ` + fmt.Sprint(rankNorm) + `)`
	fts := `WITH q AS (SELECT to_tsquery('simple', @tsquery) AS q,
			ARRAY(SELECT to_tsquery('simple', k) FROM unnest(@clauses::text[]) k) AS clauses,
			CASE WHEN @phrase::text = '' THEN NULL ELSE to_tsquery('simple', @phrase::text) END AS phrase),
		fts AS (
			SELECT ` + searchColumns + `, (` + rank + `)::float8 AS rank, ` + matchColumns("x", "false") + `
			FROM (` + ftsLegs(q) + `) x CROSS JOIN q)`
	ranked := `, ranked AS (SELECT ` + searchColumns + `, rank AS score, matched, body, phrase FROM fts)`
	if trigram {
		likes := make([]string, len(q.Fragments))
		for i := range q.Fragments {
			likes[i] = fmt.Sprintf("c.idents LIKE @pattern%d", i)
		}
		ranked = `, tri AS (
			SELECT ` + searchColumns + `, row_number() OVER (ORDER BY
				(SELECT count(*) FROM unnest(@whole::text[]) w WHERE y.idents ~ w) DESC, at DESC, key) AS pos,
				` + matchColumns("y", "k.f") + `
			FROM (` + chunkLeg(q, strings.Join(likes, " AND "), `c.idents, c.tsv`) + `) y CROSS JOIN q),
		ranked AS (
			SELECT ` + searchColumns + `, sum(1.0 / (` + fmt.Sprint(rrfK) + ` + pos))::float8 AS score,
				max(matched) AS matched, max(body) AS body, bool_or(phrase) AS phrase FROM (
				SELECT ` + searchColumns + `, row_number() OVER (ORDER BY rank DESC, at DESC, key) AS pos,
					matched, body, phrase FROM fts
				UNION ALL
				SELECT ` + searchColumns + `, pos, matched, body, phrase FROM tri) u
			GROUP BY ` + searchColumns + `)`
	}
	return fts + ranked + `,
		tiered AS (
			SELECT ` + searchColumns + `, tier, (tier * ` + fmt.Sprint(tierBand) + ` + least(matched, 99) * ` + fmt.Sprint(matchedBand) +
		` + least(body, 99) * ` + fmt.Sprint(bodyBand) + ` + CASE WHEN type = 'message' THEN ` + fmt.Sprint(messageBand) + ` ELSE 0 END + b / (1 + b))::float8 AS score
			FROM (SELECT r.*, CASE WHEN phrase THEN 2 WHEN matched >= cardinality(@clauses::text[]) THEN 1 ELSE 0 END AS tier,
				score AS b FROM ranked r) z)
		SELECT ` + searchColumns + `, score, tier FROM tiered
		WHERE @after_score::float8 IS NULL OR score < @after_score
			OR (score = @after_score AND (at < @after_at OR (at = @after_at AND key > @after_key)))
		ORDER BY score DESC, at DESC, key
		LIMIT @limit`
}

// likePattern turns a fragment into a LIKE pattern that matches it
// anywhere.
func likePattern(s string) string {
	s = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
	return "%" + s + "%"
}

// SearchCandidates returns matches ranked by how they match (searchSQL),
// then relevance, then recency, each with its Match. The
// caller filters them by permission and pages through with After, adding
// the repositories it found unreadable to SkipRepos, so that later pages
// spend no rows on them. Turns under quarantine never match.
//
// Each kind of item contributes its searchCap newest matches, ranked by
// ts_rank_cd with weights and length normalization. When the trigram index
// is enabled and the query has identifier fragments, the searchCap newest
// chunks whose identifiers contain all of them form a second ranking,
// fused with the first by reciprocal rank fusion. The repositories to skip are left out
// before ranking, so with fusion a later page can rank an item higher than
// it ranked before; the caller drops what it has seen.
func (s *Store) SearchCandidates(ctx context.Context, q SearchQuery, limit int) ([]SearchCandidate, error) {
	if q.TSQuery == "" {
		return nil, errors.New("empty search query")
	}
	// a chunk's identifiers include those of its tool calls and output
	trigram := s.trigram.Load() && len(q.Fragments) > 0 && !q.ProseOnly
	frag := make([]bool, len(q.Clauses))
	copy(frag, q.FragmentClauses)
	args := pgx.NamedArgs{"tsquery": q.TSQuery, "clauses": nonNil(q.Clauses), "frag": frag, "phrase": q.Phrase, "repo": q.Repo, "attributes": attributeFilters(q.Attributes), "person": q.Person,
		"harness": q.Harness, "skip": nonNil(q.SkipRepos), "own": nonNil(q.Own), "cap": searchCap, "limit": limit,
		"after_score": nil, "after_at": nil, "after_key": "", "room": nullable(q.Room)}
	if q.Since != nil {
		args["since"] = *q.Since
	}
	if q.Until != nil {
		args["until"] = *q.Until
	}
	if q.After != nil {
		args["after_score"], args["after_at"], args["after_key"] = q.After.Rank, q.After.At, q.After.Key
	}
	if trigram {
		whole := make([]string, len(q.Fragments))
		for i, f := range q.Fragments {
			args[fmt.Sprintf("pattern%d", i)] = likePattern(f)
			// the fragment between the characters that join identifiers
			whole[i] = `(^|[ /._:@-])` + regexp.QuoteMeta(f) + `($|[ /._:@-])`
		}
		args["whole"] = whole
	}
	// An unnamed statement is planned with its parameters every time: a
	// cached generic plan cannot estimate how many items a query matches.
	rows, err := s.pool.Query(ctx, searchSQL(q, trigram), pgx.QueryExecModeExec, args)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (SearchCandidate, error) {
		var (
			c    SearchCandidate
			kind string
			tier int
		)
		err := r.Scan(&c.Type, &c.Key, &c.ID, &c.SessionID, &c.RoomID, &kind, &c.Room.Key, &c.Room.DirectPerson,
			&c.Repo, &c.Repos, &c.Unscoped, &c.Harness, &c.Owner.Person, &c.Owner.DisplayName, &c.TurnSeq, &c.At, &c.Rank, &tier)
		c.Match = []api.Match{api.MatchSome, api.MatchAll, api.MatchPhrase}[min(max(tier, 0), 2)]
		if len(c.Repos) == 0 {
			c.Repos = nil
		}
		c.Room.ID, c.Room.Kind = c.RoomID, api.RoomKind(kind)
		c.Owner.SessionID = c.SessionID
		if c.Type == "turn" && c.Key != c.ID {
			c.Chunk = c.Key
		}
		return c, err
	})
}

// Snippets fills in the snippets of hits, highlighting the query's matches
// in the text of each hit: a message, a chunk, a turn that is not chunked
// yet, or a summary. It reads only the texts of the hits.
func (s *Store) Snippets(ctx context.Context, q textsearch.Query, hits []api.SearchHit) error {
	var (
		messages, turns, summaries []string
		chunkSessions              []string
		chunkSeqs                  []int64
		chunkParts, chunkBytes     []int
		chunkAts                   []time.Time
	)
	for _, h := range hits {
		switch {
		case h.Type == "message":
			messages = append(messages, h.ID)
		case h.Type == "summary":
			summaries = append(summaries, h.ID)
		case h.Chunk != "":
			ref, err := api.ParseChunkID(h.Chunk)
			if err != nil {
				return err
			}
			chunkSessions, chunkSeqs = append(chunkSessions, ref.SessionID), append(chunkSeqs, ref.TurnSeq)
			chunkParts, chunkBytes = append(chunkParts, ref.Part), append(chunkBytes, ref.Byte)
			chunkAts = append(chunkAts, h.At)
		default:
			turns = append(turns, h.ID)
		}
	}
	texts := map[string]string{}
	for _, read := range []struct {
		prefix, sql string
		args        []any
		n           int
	}{
		{"message/", `SELECT id::text, CASE WHEN subject = '' THEN body ELSE subject || E'\n' || body END
			FROM messages WHERE id = ANY($1::uuid[]) AND retracted_at IS NULL`,
			[]any{messages}, len(messages)},
		{"summary/", `SELECT session_id::text, text FROM summaries WHERE session_id = ANY($1::uuid[])`,
			[]any{summaries}, len(summaries)},
		{"turn/", `SELECT id::text, index_text FROM turns WHERE id = ANY($1::uuid[])`, []any{turns}, len(turns)},
		{"chunk/", `SELECT c.session_id::text || '/' || c.turn_seq || '/' || c.part ||
				CASE WHEN c.part_byte > 0 THEN '@' || c.part_byte ELSE '' END, c.body
			FROM turn_chunks c JOIN unnest($1::uuid[], $2::bigint[], $3::int[], $4::int[], $5::timestamptz[])
				AS k(session_id, turn_seq, part, part_byte, created_at)
				ON c.session_id = k.session_id AND c.turn_seq = k.turn_seq AND c.part = k.part
					AND c.part_byte = k.part_byte AND c.created_at = k.created_at`,
			[]any{chunkSessions, chunkSeqs, chunkParts, chunkBytes, chunkAts}, len(chunkSessions)},
	} {
		if read.n == 0 {
			continue
		}
		rows, err := s.pool.Query(ctx, read.sql, read.args...)
		if err != nil {
			return err
		}
		var id, text string
		if _, err := pgx.ForEachRow(rows, []any{&id, &text}, func() error {
			texts[read.prefix+id] = text
			return nil
		}); err != nil {
			return err
		}
	}
	for i, h := range hits {
		key := h.Type + "/" + h.ID
		if h.Chunk != "" {
			key = "chunk/" + h.Chunk
		}
		hits[i].Snippet = q.Highlight(texts[key], SnippetRunes)
	}
	return nil
}
