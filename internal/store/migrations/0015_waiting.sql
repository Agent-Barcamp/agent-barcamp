-- Questions to a scope nobody holds wait for the next session that does.

ALTER TABLE messages
    -- set for a question that reached no running session when it was posted
    ADD COLUMN scope_waits boolean NOT NULL DEFAULT false,
    -- when a waiting question was handed to the sessions in scoped_to
    ADD COLUMN reached_at  timestamptz;
CREATE INDEX messages_waiting ON messages (scope_kind, scope_repo, scope_key)
    WHERE scope_waits AND retracted_at IS NULL;
