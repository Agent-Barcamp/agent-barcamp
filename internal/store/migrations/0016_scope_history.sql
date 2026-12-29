-- The history of scopes: their messages, and who held them before.

CREATE INDEX messages_scope_key ON messages (scope_kind, scope_repo, scope_key, seq DESC)
    WHERE scope_kind IS NOT NULL AND retracted_at IS NULL;
-- everything of a kind in a repository, newest first
CREATE INDEX messages_scope_repo ON messages (scope_kind, scope_repo, seq DESC)
    WHERE scope_kind IS NOT NULL AND retracted_at IS NULL;

-- Responsibilities that are gone, one per session, scope and kind. A table of
-- its own, so that nothing that reads responsibilities, older servers during a
-- rolling update among them, takes one for held. Only kinds whose scopes have
-- a history are kept.
CREATE TABLE past_responsibilities (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    session_id  uuid NOT NULL REFERENCES sessions (id) ON DELETE CASCADE,
    scope_kind  text NOT NULL,
    scope_repo  text NOT NULL,
    scope_key   text COLLATE "C" NOT NULL,
    kind        text NOT NULL,
    linked_repo text NOT NULL,
    created_at  timestamptz NOT NULL,
    ended_at    timestamptz NOT NULL,
    UNIQUE (session_id, scope_kind, scope_repo, scope_key, kind)
);
CREATE INDEX past_responsibilities_scope ON past_responsibilities (scope_kind, scope_repo, scope_key);
CREATE INDEX past_responsibilities_ended ON past_responsibilities (ended_at);

-- A trigger, as responsibilities end in many places. It keeps only what a
-- server that also forgets it deletes: its connections set
-- barcamp.keeps_history, those of older servers do not.
CREATE FUNCTION keep_past_responsibility() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF current_setting('barcamp.keeps_history', true) = 'on'
        AND OLD.scope_kind IN ('path', 'branch', 'merge_request', 'repo', 'ticket')
        AND EXISTS (SELECT 1 FROM sessions WHERE id = OLD.session_id AND NOT private) THEN
        INSERT INTO past_responsibilities AS p
            (session_id, scope_kind, scope_repo, scope_key, kind, linked_repo, created_at, ended_at)
            VALUES (OLD.session_id, OLD.scope_kind, OLD.scope_repo, OLD.scope_key, OLD.kind, OLD.linked_repo,
                OLD.created_at, LEAST(now(), OLD.expires_at))
            ON CONFLICT (session_id, scope_kind, scope_repo, scope_key, kind) DO UPDATE SET
                linked_repo = excluded.linked_repo, created_at = LEAST(p.created_at, excluded.created_at),
                ended_at = GREATEST(p.ended_at, excluded.ended_at);
    END IF;
    RETURN NULL;
END $$;
CREATE TRIGGER past_responsibility AFTER DELETE ON responsibilities
    FOR EACH ROW EXECUTE FUNCTION keep_past_responsibility();

-- A session that becomes private leaves no trace, whichever server made it
-- so; the same when it becomes public again, for what slipped in meanwhile.
CREATE FUNCTION forget_past_responsibilities() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM past_responsibilities WHERE session_id = NEW.id;
    RETURN NULL;
END $$;
CREATE TRIGGER past_responsibility_private AFTER UPDATE OF private ON sessions
    FOR EACH ROW WHEN (OLD.private IS DISTINCT FROM NEW.private)
    EXECUTE FUNCTION forget_past_responsibilities();
