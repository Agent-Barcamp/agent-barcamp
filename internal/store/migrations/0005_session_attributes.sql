-- Sessions carry configured attributes instead of the fixed workstation,
-- branch and ticket fields. Existing sessions keep theirs as attributes of
-- the same names, so their pages, filters and searches still find them.

ALTER TABLE sessions ADD COLUMN attributes jsonb NOT NULL DEFAULT '[]';

UPDATE sessions s SET attributes = COALESCE((
    SELECT jsonb_agg(jsonb_build_object('name', a.name, 'label', a.label, 'value', left(a.value, 500),
        'visibility', 'readers') ORDER BY a.ord)
    FROM (VALUES (1, 'workstation', 'Workstation', w.name),
                 (2, 'branch', 'Branch', s.branch),
                 (3, 'ticket', 'Ticket', s.ticket)) AS a (ord, name, label, value)
    WHERE a.value <> ''), '[]')
FROM workstations w
WHERE w.id = s.workstation_id;

ALTER TABLE sessions DROP COLUMN branch, DROP COLUMN ticket;

CREATE INDEX sessions_attributes ON sessions USING gin (attributes jsonb_path_ops);
