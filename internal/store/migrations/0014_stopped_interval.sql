-- The last time a session was stopped and came back: what was sent to it in
-- between is marked as sent while it was stopped.
ALTER TABLE sessions ADD COLUMN stopped_at timestamptz, ADD COLUMN revived_at timestamptz;
