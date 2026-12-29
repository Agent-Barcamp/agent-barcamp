-- Rooms go away: what a repository or task room's threads began with is about
-- its repository or ticket, so that the scope's page shows it. Answers and
-- replies are about what their thread is. Nothing is pinned, delivered or
-- waiting through this.
UPDATE messages m SET
    scope_kind = CASE r.kind WHEN 'repo' THEN 'repo' ELSE 'ticket' END,
    scope_repo = CASE r.kind WHEN 'repo' THEN r.key ELSE '' END,
    scope_key  = CASE r.kind WHEN 'task' THEN r.key ELSE '' END
FROM rooms r
WHERE r.id = m.room_id AND r.kind IN ('repo', 'task')
    AND m.thread_id IS NULL AND m.kind <> 'answer' AND m.scope_kind IS NULL;
