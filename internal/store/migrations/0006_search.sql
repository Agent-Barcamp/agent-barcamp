-- Search over chunks of turns, identifier terms for messages and
-- summaries, and the search log.

-- A turn is indexed as chunks of a few kilobytes along its parts, each
-- with a weighted tsvector: the turn's context (A), prompts and assistant
-- text (B), tool calls (C) and tool output (D), each followed by the
-- expansion of its identifiers. Chunks are partitioned like turns and
-- share their created_at, so a time-bounded search prunes both. The
-- server deletes a turn's chunks with the turn; there is no foreign key,
-- because one would keep empty turn partitions from being dropped.
CREATE TABLE turn_chunks (
    session_id uuid NOT NULL,
    turn_seq   bigint NOT NULL,
    created_at timestamptz NOT NULL,
    -- where the chunk starts: the part of the turn, the byte in the part
    part       integer NOT NULL,
    part_byte  integer NOT NULL,
    body       text NOT NULL,
    -- identifier-like words, for the optional trigram index
    idents     text NOT NULL,
    tsv        tsvector NOT NULL,
    PRIMARY KEY (session_id, turn_seq, created_at, part, part_byte)
) PARTITION BY RANGE (created_at);
CREATE INDEX turn_chunks_tsv ON turn_chunks USING gin (tsv);
CREATE INDEX turn_chunks_created ON turn_chunks (created_at);

-- One chunk partition for every existing turn partition, so that older
-- turns can be chunked.
DO $$
DECLARE
    p record;
BEGIN
    FOR p IN SELECT c.relname, pg_get_expr(c.relpartbound, c.oid) AS bound
        FROM pg_inherits i
        JOIN pg_class c ON c.oid = i.inhrelid
        JOIN pg_class t ON t.oid = i.inhparent
        WHERE t.relname = 'turns' AND t.relnamespace = to_regnamespace(current_schema())::oid
    LOOP
        EXECUTE format('CREATE TABLE %I PARTITION OF turn_chunks %s',
            replace(p.relname, 'turns_', 'turn_chunks_'), p.bound);
    END LOOP;
END $$;

-- Turns uploaded before chunks keep their index_text until a background
-- job has chunked them; chunked turns keep an empty one, which a later
-- migration drops.
ALTER TABLE turns ADD COLUMN chunked boolean NOT NULL DEFAULT false;
CREATE INDEX turns_unchunked ON turns (created_at) WHERE NOT chunked;

-- The expansion of identifiers in messages and summaries; NULL until the
-- background job has filled it for rows written before. Search matches
-- the text and its expansion together, so a query may find one word in
-- each.
ALTER TABLE messages ADD COLUMN terms_tsv tsvector;
DROP INDEX messages_body_tsv;
CREATE INDEX messages_search ON messages USING gin ((body_tsv || COALESCE(terms_tsv, ''::tsvector)));
CREATE INDEX messages_unexpanded ON messages (created_at) WHERE terms_tsv IS NULL;
ALTER TABLE summaries ADD COLUMN terms_tsv tsvector;
DROP INDEX summaries_tsv;
CREATE INDEX summaries_search ON summaries USING gin ((tsv || COALESCE(terms_tsv, ''::tsvector)));

-- The searches people and their sessions made, to measure search: the
-- query, filters, the hits' keys and sessions in rank order, and the
-- latency. Searches from private sessions are not logged. Opening a hit
-- afterwards records its rank in search_opens.
CREATE TABLE search_log (
    id         bigserial PRIMARY KEY,
    person     text NOT NULL,
    session_id uuid,
    at         timestamptz NOT NULL DEFAULT now(),
    query      text NOT NULL,
    filters    jsonb NOT NULL DEFAULT '{}',
    relaxed    boolean NOT NULL DEFAULT false,
    hit_keys   text[] NOT NULL,
    hit_sessions text[] NOT NULL,
    latency_ms integer NOT NULL
);
CREATE INDEX search_log_person ON search_log (person, at DESC);
CREATE INDEX search_log_at ON search_log (at);

CREATE TABLE search_opens (
    search_id bigint NOT NULL REFERENCES search_log (id) ON DELETE CASCADE,
    hit_key   text NOT NULL,
    -- the hit's position in the results, from 1
    rank      integer NOT NULL,
    at        timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (search_id, hit_key)
);
