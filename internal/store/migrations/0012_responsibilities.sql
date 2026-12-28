-- Responsibilities and messages addressed by scope.

CREATE TABLE responsibilities (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    session_id    uuid NOT NULL REFERENCES sessions (id) ON DELETE CASCADE,
    scope_kind    text NOT NULL,
    scope_repo    text NOT NULL DEFAULT '',
    -- "C" so that the keys below a directory are a range of the index
    scope_key     text COLLATE "C" NOT NULL,
    kind          text NOT NULL,
    origin        text NOT NULL,
    -- the session's repository when it took the scope, which reads a
    -- ticket's responsibility like a repository linked to its room
    linked_repo   text NOT NULL DEFAULT '',
    while_session boolean NOT NULL DEFAULT false,
    until_subject boolean NOT NULL DEFAULT false,
    expires_at    timestamptz NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    checked_at    timestamptz,
    UNIQUE (session_id, scope_kind, scope_repo, scope_key, kind)
);
CREATE INDEX responsibilities_scope ON responsibilities (scope_kind, scope_repo, scope_key);
CREATE INDEX responsibilities_expires ON responsibilities (expires_at);
CREATE INDEX responsibilities_subject ON responsibilities (checked_at) WHERE until_subject;

-- What a session was told already, so that it is told once: a pinned
-- message's or a claim's id.
CREATE TABLE scope_seen (
    session_id uuid NOT NULL REFERENCES sessions (id) ON DELETE CASCADE,
    item_id    uuid NOT NULL,
    seen_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (session_id, item_id)
);
CREATE INDEX scope_seen_item ON scope_seen (item_id);

ALTER TABLE messages
    ADD COLUMN scope_kind     text,
    ADD COLUMN scope_repo     text,
    ADD COLUMN scope_key      text COLLATE "C",
    -- the sessions a question's scope reached, whose inbox holds it
    ADD COLUMN scoped_to      uuid[] NOT NULL DEFAULT '{}',
    ADD COLUMN pinned         boolean NOT NULL DEFAULT false,
    -- set when the pin ends with its subject
    ADD COLUMN pin_tracked    boolean NOT NULL DEFAULT false,
    ADD COLUMN pin_checked_at timestamptz;
CREATE INDEX messages_pinned ON messages (scope_kind, scope_repo, scope_key)
    WHERE pinned AND retracted_at IS NULL;

-- Sessions an event concerns besides those of its room: the ones a scope
-- reached without their joining it.
ALTER TABLE events ADD COLUMN sessions uuid[] NOT NULL DEFAULT '{}';
CREATE INDEX deliveries_event ON deliveries (event_seq);
