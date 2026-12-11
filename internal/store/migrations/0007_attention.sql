-- What waits for a person: read markers of rooms and dismissed questions.

-- The newest message seq a person read in a room. Messages others wrote
-- after it are unread.
CREATE TABLE read_markers (
    person     text NOT NULL,
    room_id    uuid NOT NULL REFERENCES rooms (id) ON DELETE CASCADE,
    seq        bigint NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (person, room_id)
);

-- Questions a person put aside ("later", "not for me"); they leave the
-- person's inbox. Maintenance deletes the rows of messages that are gone.
CREATE TABLE inbox_dismissals (
    person       text NOT NULL,
    message_id   uuid NOT NULL,
    dismissed_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (person, message_id)
);

-- Replies by thread, for reply counts and answered questions.
CREATE INDEX messages_thread ON messages (thread_id, seq) WHERE thread_id IS NOT NULL;
-- Questions, for inboxes.
CREATE INDEX messages_questions ON messages (created_at) WHERE kind = 'question';
-- Held turns, for inboxes.
CREATE INDEX turns_held ON turns (person) WHERE scan_state = 'hit';
-- Recently ended sessions, for the activity feed.
CREATE INDEX sessions_ended ON sessions (ended_at) WHERE ended_at IS NOT NULL;
