-- Retraction of deleted messages from the transcripts that received them.

-- A deleted message that reached sessions keeps its row, hidden from every
-- read, until the retraction job has redacted it from their turns: the row
-- is the only place its text lives, and the job reads it from there into
-- memory. The job then hard-deletes the row.
ALTER TABLE messages ADD COLUMN retracted_at timestamptz;

-- One job per deleted message that reached sessions. It names the sessions
-- and when the message reached them, never the text.
CREATE TABLE retractions (
    message_id uuid PRIMARY KEY,
    sessions   uuid[] NOT NULL,
    delivered  timestamptz[] NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    -- When the job may be claimed; a claim moves it ahead by the lease.
    not_before timestamptz NOT NULL DEFAULT now(),
    attempts   integer NOT NULL DEFAULT 0,
    last_error text NOT NULL DEFAULT ''
);
CREATE INDEX retractions_due ON retractions (not_before);
