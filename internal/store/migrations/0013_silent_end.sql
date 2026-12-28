-- The server stops sessions it has not heard from. silent_end is the
-- ended_at it set then: only while the two are equal does a heartbeat
-- revive the session.
ALTER TABLE sessions ADD COLUMN silent_end timestamptz;
