-- Rooms are gone: a membership only says that a session takes part in a
-- direct conversation. Nothing else is dropped or renamed, as 0.18.0 servers
-- run against this schema during a rolling update and after a rollback.
-- read_markers is not used any more either; 0.18.0 still writes it, so a
-- later release drops it.
DELETE FROM memberships m USING rooms r WHERE r.id = m.room_id AND r.kind <> 'direct';
