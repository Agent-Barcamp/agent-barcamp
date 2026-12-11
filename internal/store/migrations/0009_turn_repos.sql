-- Repositories per turn: a turn is filed under the repositories it
-- touched, not under its session's repository.

-- The repositories a turn touched, sorted; its access control. Its search
-- chunks carry a copy, so that search filters and skips repositories
-- before it joins turns.
ALTER TABLE turns ADD COLUMN repos text[] NOT NULL DEFAULT '{}';
ALTER TABLE turn_chunks ADD COLUMN repos text[] NOT NULL DEFAULT '{}';
-- A summary is made from all turns of its session: it carries their
-- repositories, and unscoped says one of them touched none.
ALTER TABLE summaries ADD COLUMN repos text[] NOT NULL DEFAULT '{}';
ALTER TABLE summaries ADD COLUMN unscoped boolean NOT NULL DEFAULT false;
-- Every repository a session worked in, for listing it.
ALTER TABLE sessions ADD COLUMN repos text[] NOT NULL DEFAULT '{}';

-- What was stored before keeps the access it had: its session's
-- repository.
UPDATE sessions SET repos = ARRAY[repo] WHERE repo <> '';
UPDATE turns t SET repos = s.repos FROM sessions s WHERE s.id = t.session_id AND s.repo <> '';
UPDATE turn_chunks c SET repos = s.repos FROM sessions s WHERE s.id = c.session_id AND s.repo <> '';
UPDATE summaries m SET repos = s.repos, unscoped = s.repo = '' FROM sessions s WHERE s.id = m.session_id;

CREATE INDEX sessions_repos ON sessions USING gin (repos);
