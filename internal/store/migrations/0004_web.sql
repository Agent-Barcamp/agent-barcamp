-- Web sign-in, and groups that are refreshed from the identity provider.

-- Refresh tokens are sealed by the server before they are stored. Groups
-- count only while groups_refreshed_at is recent enough; a failed refresh
-- sets refresh_attempted_at so the next attempt waits a full interval.
ALTER TABLE workstations
    ADD COLUMN refresh_token        text,
    ADD COLUMN groups_refreshed_at  timestamptz NOT NULL DEFAULT now(),
    ADD COLUMN refresh_attempted_at timestamptz;

CREATE TABLE web_sessions (
    id_sha256            bytea PRIMARY KEY,
    person               text NOT NULL,
    display_name         text NOT NULL DEFAULT '',
    groups               text[] NOT NULL DEFAULT '{}',
    csrf_token           text NOT NULL,
    refresh_token        text,
    groups_refreshed_at  timestamptz NOT NULL DEFAULT now(),
    refresh_attempted_at timestamptz,
    created_at           timestamptz NOT NULL DEFAULT now(),
    expires_at           timestamptz NOT NULL
);
CREATE INDEX web_sessions_person ON web_sessions (person);
CREATE INDEX web_sessions_expires ON web_sessions (expires_at);

-- "Mine" lists and deletes a person's messages.
CREATE INDEX messages_author ON messages (author_person, created_at);
CREATE INDEX sessions_started ON sessions (started_at DESC);
