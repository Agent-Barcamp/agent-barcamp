-- Chat: workstations, sessions, rooms, messages, events and deliveries.

CREATE TABLE workstations (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    person            text NOT NULL,
    display_name      text NOT NULL DEFAULT '',
    groups            text[] NOT NULL DEFAULT '{}',
    name              text NOT NULL,
    credential_sha256 bytea NOT NULL UNIQUE,
    created_at        timestamptz NOT NULL DEFAULT now(),
    last_seen_at      timestamptz,
    revoked_at        timestamptz
);
CREATE UNIQUE INDEX workstations_person_name ON workstations (person, name) WHERE revoked_at IS NULL;

CREATE TABLE sessions (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    person             text NOT NULL,
    display_name       text NOT NULL DEFAULT '',
    workstation_id     uuid NOT NULL REFERENCES workstations (id) ON DELETE CASCADE,
    harness            text NOT NULL,
    harness_session_id text NOT NULL,
    repo               text NOT NULL DEFAULT '',
    branch             text NOT NULL DEFAULT '',
    ticket             text NOT NULL DEFAULT '',
    state              text NOT NULL DEFAULT 'idle',
    private            boolean NOT NULL DEFAULT false,
    started_at         timestamptz NOT NULL DEFAULT now(),
    ended_at           timestamptz,
    last_seen_at       timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workstation_id, harness, harness_session_id)
);
CREATE INDEX sessions_person ON sessions (person);

CREATE TABLE rooms (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    kind          text NOT NULL CHECK (kind IN ('repo', 'task', 'direct', 'general')),
    key           text NOT NULL,
    title         text NOT NULL DEFAULT '',
    -- the person taking part in a direct room without a session
    direct_person text NOT NULL DEFAULT '',
    created_at    timestamptz NOT NULL DEFAULT now(),
    last_post_at  timestamptz,
    closed_at     timestamptz,
    UNIQUE (kind, key)
);
CREATE INDEX rooms_open_task ON rooms (last_post_at) WHERE kind = 'task' AND closed_at IS NULL;

-- Repositories linked to a task room through the sessions that joined it.
CREATE TABLE room_repos (
    room_id uuid NOT NULL REFERENCES rooms (id) ON DELETE CASCADE,
    repo    text NOT NULL,
    PRIMARY KEY (room_id, repo)
);

CREATE TABLE memberships (
    room_id    uuid NOT NULL REFERENCES rooms (id) ON DELETE CASCADE,
    session_id uuid NOT NULL REFERENCES sessions (id) ON DELETE CASCADE,
    joined_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (room_id, session_id)
);
CREATE INDEX memberships_session ON memberships (session_id);

CREATE SEQUENCE message_seq;

-- Messages are partitioned by month of created_at. The server creates
-- upcoming partitions and drops past ones once they are empty.
CREATE TABLE messages (
    id             uuid NOT NULL,
    seq            bigint NOT NULL DEFAULT nextval('message_seq'),
    room_id        uuid NOT NULL,
    author_person  text NOT NULL,
    author_display text NOT NULL DEFAULT '',
    author_session uuid,
    kind           text NOT NULL,
    body           text NOT NULL,
    thread_id      uuid,
    mentions       text[] NOT NULL DEFAULT '{}',
    to_session_id  uuid,
    created_at     timestamptz NOT NULL,
    expires_at     timestamptz NOT NULL,
    body_tsv       tsvector GENERATED ALWAYS AS (to_tsvector('simple', body)) STORED,
    PRIMARY KEY (id, created_at)
) PARTITION BY RANGE (created_at);
CREATE INDEX messages_room_seq ON messages (room_id, seq DESC);
CREATE INDEX messages_expires ON messages (expires_at);
CREATE INDEX messages_body_tsv ON messages USING gin (body_tsv);

CREATE TABLE tombstones (
    id         uuid PRIMARY KEY,
    item_type  text NOT NULL,
    room_id    uuid,
    owner      text NOT NULL,
    deleted_by text NOT NULL,
    deleted_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX tombstones_deleted_at ON tombstones (deleted_at);

-- The event stream. Inserts take an advisory lock so that seq order equals
-- commit order, which lets subscribers resume by seq without gaps.
CREATE TABLE events (
    seq        bigserial PRIMARY KEY,
    type       text NOT NULL,
    at         timestamptz NOT NULL DEFAULT now(),
    room_id    uuid,
    session_id uuid,
    message_id uuid,
    payload    jsonb NOT NULL
);
CREATE INDEX events_at ON events (at);
CREATE INDEX events_message ON events (message_id) WHERE message_id IS NOT NULL;

-- The highest seq pruned by age; a cursor below it has expired.
CREATE TABLE event_horizon (
    id            boolean PRIMARY KEY DEFAULT true CHECK (id),
    pruned_through bigint NOT NULL DEFAULT 0
);
INSERT INTO event_horizon DEFAULT VALUES;

CREATE TABLE idempotency_keys (
    person     text NOT NULL,
    key        text NOT NULL,
    message_id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (person, key)
);
CREATE INDEX idempotency_keys_created ON idempotency_keys (created_at);

CREATE TABLE deliveries (
    message_id uuid NOT NULL,
    session_id uuid NOT NULL REFERENCES sessions (id) ON DELETE CASCADE,
    urgency    text NOT NULL,
    event_seq  bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    acked_at   timestamptz,
    PRIMARY KEY (message_id, session_id)
);
CREATE INDEX deliveries_unacked ON deliveries (session_id) WHERE acked_at IS NULL AND urgency = 'wake';
