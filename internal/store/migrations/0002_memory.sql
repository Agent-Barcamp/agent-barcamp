-- Session memory: transcript turns, summaries, pins, the transcript access
-- log, and the queue of object-storage deletions.

-- Events addressed to a person reach every workstation of that person,
-- whatever rooms its sessions joined.
ALTER TABLE events ADD COLUMN person text;

-- Turns are partitioned by month of created_at, like messages. A turn is
-- unique by (session_id, turn_seq); uploads keep that under a lock on the
-- session row, because a unique index of a partitioned table must contain
-- the partition key.
CREATE TABLE turns (
    id               uuid NOT NULL DEFAULT gen_random_uuid(),
    session_id       uuid NOT NULL,
    turn_seq         bigint NOT NULL,
    person           text NOT NULL,
    created_at       timestamptz NOT NULL,
    updated_at       timestamptz NOT NULL DEFAULT now(),
    entry_keys       text[] NOT NULL,
    redactions       jsonb NOT NULL DEFAULT '[]',
    -- The entries as JSON, unless they live in object storage under body_key.
    -- bytea rather than jsonb, which refuses \u0000 in strings.
    body             bytea,
    body_key         text,
    body_size        integer NOT NULL,
    -- The searchable text, capped; bodies in object storage keep the rest.
    index_text       text NOT NULL,
    tsv              tsvector GENERATED ALWAYS AS (to_tsvector('simple', index_text)) STORED,
    -- none (no scanner), pending, clean, hit (quarantined) or released.
    scan_state       text NOT NULL DEFAULT 'none'
        CHECK (scan_state IN ('none', 'pending', 'clean', 'hit', 'released')),
    scan_lease       timestamptz,
    scan_attempts    integer NOT NULL DEFAULT 0,
    quarantine_rules text[] NOT NULL DEFAULT '{}',
    CHECK ((body IS NULL) <> (body_key IS NULL)),
    PRIMARY KEY (session_id, turn_seq, created_at)
) PARTITION BY RANGE (created_at);
CREATE INDEX turns_id ON turns (id);
CREATE INDEX turns_created ON turns (created_at);
CREATE INDEX turns_person ON turns (person, created_at);
CREATE INDEX turns_tsv ON turns USING gin (tsv);
CREATE INDEX turns_scan_pending ON turns (created_at) WHERE scan_state = 'pending';

-- One summary per session. Rows in state pending or failed are bookkeeping
-- for the summarizer and never shown.
CREATE TABLE summaries (
    session_id    uuid PRIMARY KEY,
    person        text NOT NULL,
    state         text NOT NULL CHECK (state IN ('pending', 'done', 'failed')),
    text          text NOT NULL DEFAULT '',
    model         text NOT NULL DEFAULT '',
    attempts      integer NOT NULL DEFAULT 0,
    claimed_until timestamptz,
    created_at    timestamptz NOT NULL DEFAULT now(),
    tsv           tsvector GENERATED ALWAYS AS (to_tsvector('simple', text)) STORED
);
CREATE INDEX summaries_tsv ON summaries USING gin (tsv);
CREATE INDEX summaries_created ON summaries (created_at);

-- Tokens the summarizer used per UTC day, shared by every replica.
CREATE TABLE summarizer_usage (
    day    date PRIMARY KEY,
    tokens bigint NOT NULL DEFAULT 0
);

CREATE TABLE pins (
    session_id uuid PRIMARY KEY,
    reason     text NOT NULL,
    pinned_by  text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    until      timestamptz NOT NULL
);

-- Who read whose transcript and when, never what.
CREATE TABLE access_log (
    id             bigserial PRIMARY KEY,
    owner          text NOT NULL,
    session_id     uuid NOT NULL,
    reader         text NOT NULL,
    reader_display text NOT NULL DEFAULT '',
    via            text NOT NULL,
    at             timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX access_log_owner ON access_log (owner, id DESC);
CREATE INDEX access_log_at ON access_log (at);

-- Object-storage keys to delete once not_before has passed. A deletion
-- queues its keys in the transaction that deletes the rows; an upload
-- queues its new key an hour ahead before writing the object and removes
-- it from the queue when the row referencing it commits. A crash at any
-- point therefore leaves a queued key, never an orphaned object.
CREATE TABLE object_deletions (
    key        text PRIMARY KEY,
    not_before timestamptz NOT NULL DEFAULT now(),
    attempts   integer NOT NULL DEFAULT 0,
    last_error text NOT NULL DEFAULT ''
);
CREATE INDEX object_deletions_due ON object_deletions (not_before);
