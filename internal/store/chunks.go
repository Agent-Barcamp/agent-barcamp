package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/textsearch"
	"github.com/Agent-Barcamp/agent-barcamp/internal/transcript"
)

// maxIdents caps the identifiers of a chunk kept for the trigram index.
const maxIdents = 4 << 10

// chunkContext is what a turn's chunks are indexed with besides their text:
// the turn's repositories and its session's attributes.
type chunkContext struct {
	repos      []string
	attributes []api.Attribute
}

// fields returns the repositories and the values of the attributes
// everyone who reads the session sees; values only its owner sees are left
// out, as search shows hits to every reader.
func (c chunkContext) fields() []string {
	out := slices.Clone(c.repos)
	for _, a := range api.ReaderAttributes(c.attributes) {
		out = append(out, a.Value)
	}
	return out
}

// sessionAttributes returns the attributes of a session.
func sessionAttributes(ctx context.Context, q querier, sessionID string) ([]api.Attribute, error) {
	var attrs []api.Attribute
	err := q.QueryRow(ctx, `SELECT attributes FROM sessions WHERE id = $1`, sessionID).Scan(&attrs)
	return attrs, notFound(err)
}

// clean removes NUL characters, which PostgreSQL text refuses.
func clean(s string) string { return strings.ReplaceAll(s, "\x00", "") }

// withTerms is a field's text followed by the expansion of its identifiers.
func withTerms(s string) string {
	s = clean(s)
	if terms := textsearch.Terms(s); terms != "" {
		return s + "\n" + terms
	}
	return s
}

// contextTerms are the terms of a summary: its session's context with its
// expansion, then the expansion of its text.
func contextTerms(c chunkContext, text string) string {
	return withTerms(textsearch.Header(c.fields(), "", nil)) + "\n" + textsearch.Terms(clean(text))
}

// writeChunks replaces the chunks of a turn with those of its entries.
func writeChunks(ctx context.Context, tx pgx.Tx, sessionID string, turnSeq int64, createdAt time.Time,
	c chunkContext, entries []api.TranscriptEntry) error {
	if _, err := tx.Exec(ctx, `DELETE FROM turn_chunks WHERE session_id = $1 AND turn_seq = $2 AND created_at = $3`,
		sessionID, turnSeq, createdAt); err != nil {
		return err
	}
	parts := transcript.Parts(entries)
	var prompt string
	for _, p := range parts {
		if p.Kind == transcript.Prompt && p.Subagent == "" {
			prompt = p.Text
			break
		}
	}
	chunks := textsearch.Chunks(parts)
	if len(chunks) == 0 {
		return nil
	}
	var (
		partIdx, partByte                              []int
		body, idents, header, prose, calls, toolOutput []string
	)
	for _, ch := range chunks {
		partIdx, partByte = append(partIdx, ch.Part), append(partByte, ch.Byte)
		body = append(body, clean(ch.Body))
		idents = append(idents, textsearch.Identifiers(clean(ch.Prose+"\n"+ch.Calls+"\n"+ch.Output), maxIdents))
		header = append(header, withTerms(textsearch.Header(c.fields(), prompt, ch.Tools)))
		prose, calls, toolOutput = append(prose, withTerms(ch.Prose)), append(calls, withTerms(ch.Calls)),
			append(toolOutput, withTerms(ch.Output))
	}
	_, err := tx.Exec(ctx, `INSERT INTO turn_chunks (session_id, turn_seq, created_at, part, part_byte, body, idents, tsv,
			repos)
		SELECT $1, $2, $3, k.part, k.part_byte, k.body, k.idents,
			setweight(to_tsvector('simple', k.header), 'A') || setweight(to_tsvector('simple', k.prose), 'B') ||
			setweight(to_tsvector('simple', k.calls), 'C') || setweight(to_tsvector('simple', k.output), 'D'), $12
		FROM unnest($4::int[], $5::int[], $6::text[], $7::text[], $8::text[], $9::text[], $10::text[], $11::text[])
			AS k(part, part_byte, body, idents, header, prose, calls, output)`,
		sessionID, turnSeq, createdAt, partIdx, partByte, body, idents, header, prose, calls, toolOutput, nonNil(c.repos))
	return err
}

// deleteChunks deletes the chunks of turns given as parallel slices.
func deleteChunks(ctx context.Context, tx pgx.Tx, sessions []string, seqs []int64, createdAt []time.Time) error {
	if len(sessions) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `DELETE FROM turn_chunks c USING unnest($1::uuid[], $2::bigint[], $3::timestamptz[])
			AS d(session_id, turn_seq, created_at)
		WHERE c.session_id = d.session_id AND c.turn_seq = d.turn_seq AND c.created_at = d.created_at`,
		sessions, seqs, createdAt)
	return err
}

// IndexBacklog indexes up to limit items written before search used chunks
// and identifier terms: turns are chunked newest first, one transaction
// each and skipping turns another replica holds, and messages and
// summaries get their terms. It returns how many items it indexed; 0 means
// none is left. Running it again after a crash repeats nothing.
func (s *Store) IndexBacklog(ctx context.Context, bodies Bodies, limit int) (int, error) {
	done := 0
	for done < limit {
		ok, err := s.chunkOldTurn(ctx, bodies)
		if err != nil || !ok {
			if err != nil {
				return done, err
			}
			break
		}
		done++
	}
	for _, table := range []struct{ sql, update string }{
		{`SELECT id::text, body, '{}'::text[], '[]'::jsonb FROM messages WHERE terms_tsv IS NULL ORDER BY created_at DESC LIMIT $1`,
			`UPDATE messages m SET terms_tsv = to_tsvector('simple', u.terms)
				FROM unnest($1::uuid[], $2::text[]) AS u(id, terms) WHERE m.id = u.id`},
		{`SELECT m.session_id::text, m.text, m.repos, s.attributes FROM summaries m JOIN sessions s ON s.id = m.session_id
			WHERE m.state = 'done' AND m.terms_tsv IS NULL LIMIT $1`,
			`UPDATE summaries m SET terms_tsv = to_tsvector('simple', u.terms)
				FROM unnest($1::uuid[], $2::text[]) AS u(id, terms) WHERE m.session_id = u.id`},
	} {
		if done >= limit {
			break
		}
		rows, err := s.pool.Query(ctx, table.sql, limit-done)
		if err != nil {
			return done, err
		}
		var (
			ids, terms []string
			id, text   string
			c          chunkContext
		)
		if _, err := pgx.ForEachRow(rows, []any{&id, &text, &c.repos, &c.attributes}, func() error {
			ids, terms = append(ids, id), append(terms, contextTerms(c, text))
			return nil
		}); err != nil {
			return done, err
		}
		if len(ids) == 0 {
			continue
		}
		if _, err := s.pool.Exec(ctx, table.update, ids, terms); err != nil {
			return done, err
		}
		done += len(ids)
	}
	return done, nil
}

// chunkOldTurn chunks the newest turn that is not chunked yet and reports
// whether there was one.
func (s *Store) chunkOldTurn(ctx context.Context, bodies Bodies) (bool, error) {
	found := false
	err := s.tx(ctx, func(tx pgx.Tx) error {
		t, err := scanTurn(tx.QueryRow(ctx, `SELECT `+turnColumns+` FROM turns t WHERE NOT t.chunked
			ORDER BY t.created_at DESC LIMIT 1 FOR UPDATE SKIP LOCKED`))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		entries, err := t.Entries(ctx, bodies)
		if err != nil {
			return err
		}
		attrs, err := sessionAttributes(ctx, tx, t.SessionID)
		if err != nil {
			return err
		}
		c := chunkContext{repos: t.Repos, attributes: attrs}
		if err := writeChunks(ctx, tx, t.SessionID, t.TurnSeq, t.CreatedAt, c, entries); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE turns SET chunked = true, index_text = ''
			WHERE session_id = $1 AND turn_seq = $2 AND created_at = $3`, t.SessionID, t.TurnSeq, t.CreatedAt)
		return err
	})
	return found, err
}

// trigramIndex is the name of the optional trigram index on chunks.
const trigramIndex = "turn_chunks_idents_trgm"

// EnableTrigram turns on the trigram leg of search: it creates the pg_trgm
// extension if it is missing and allowed, and the trigram index on the
// identifiers of chunks if it is missing. Building the index on a filled
// table blocks writes to it meanwhile. It reports whether the leg is on;
// without the extension, search works without it.
func (s *Store) EnableTrigram(ctx context.Context) (bool, error) {
	extSchema := func() (string, error) {
		var schema string
		err := s.pool.QueryRow(ctx, `SELECT n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace
			WHERE e.extname = 'pg_trgm'`).Scan(&schema)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return schema, err
	}
	schema, err := extSchema()
	if err != nil {
		return false, err
	}
	if schema == "" {
		if _, err := s.pool.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS pg_trgm`); err != nil {
			return false, nil // not available or not allowed
		}
		if schema, err = extSchema(); err != nil || schema == "" {
			return false, err
		}
	}
	var valid bool
	err = s.pool.QueryRow(ctx, `SELECT i.indisvalid FROM pg_class c JOIN pg_index i ON i.indexrelid = c.oid
		WHERE c.relname = $1 AND c.relnamespace = to_regnamespace(current_schema())::oid`, trigramIndex).Scan(&valid)
	if errors.Is(err, pgx.ErrNoRows) {
		_, err = s.pool.Exec(ctx, `CREATE INDEX IF NOT EXISTS `+trigramIndex+` ON turn_chunks USING gin (idents `+
			pgx.Identifier{schema, "gin_trgm_ops"}.Sanitize()+`)`)
		valid = err == nil
	}
	if err != nil {
		return false, err
	}
	s.trigram.Store(valid)
	return valid, nil
}
