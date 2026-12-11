-- Questions to sessions that reach their people's inboxes after a while,
-- and where the server's re-scan found what it holds a turn for.

-- When the escalation job told the people asked through their sessions
-- that a question went unanswered and reached their inboxes. Existing
-- questions count as told.
ALTER TABLE messages ADD COLUMN escalated_at timestamptz;
UPDATE messages SET escalated_at = created_at WHERE kind = 'question';

-- What the re-scan found in a held turn: per finding the rule, the entry,
-- the line and the byte span in the entry's content, and a masked hint.
-- Never the secret itself.
ALTER TABLE turns ADD COLUMN quarantine_findings jsonb NOT NULL DEFAULT '[]';

-- A person's permanent opt-outs: no memory (no turn is stored) and no chat
-- (their sessions join no room). People without a row have both on.
CREATE TABLE preferences (
    person     text PRIMARY KEY,
    memory     boolean NOT NULL DEFAULT true,
    chat       boolean NOT NULL DEFAULT true,
    updated_at timestamptz NOT NULL DEFAULT now()
);
