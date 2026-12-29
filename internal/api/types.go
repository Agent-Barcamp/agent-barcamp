// Package api holds the wire types shared by the server, the workstation
// helper and the MCP server. docs/api.md describes the endpoints that carry
// them. Changing a type here changes the protocol: keep fields additive.
package api

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Harness names the agent runtime a session runs in.
type Harness string

// Known harnesses.
const (
	HarnessClaudeCode Harness = "claude-code"
	HarnessCodex      Harness = "codex"
	HarnessA2A        Harness = "a2a"
)

// RoomKind tells how a room is keyed and how long it lives.
type RoomKind string

// Room kinds. Free-named rooms do not exist.
const (
	RoomRepo    RoomKind = "repo"
	RoomTask    RoomKind = "task"
	RoomDirect  RoomKind = "direct"
	RoomGeneral RoomKind = "general"
)

// MessageKind decides whether and when a message is pushed into a session.
type MessageKind string

// Message kinds.
const (
	KindQuestion MessageKind = "question"
	KindAnswer   MessageKind = "answer"
	KindWarning  MessageKind = "warning"
	KindNote     MessageKind = "note"
)

// Urgency tells the helper how to deliver a message into a session.
type Urgency string

// Delivery urgencies.
const (
	// UrgencyWake delivers at once and starts a turn in an idle session.
	UrgencyWake Urgency = "wake"
	// UrgencyBoundary delivers at the session's next turn boundary.
	UrgencyBoundary Urgency = "boundary"
	// UrgencyNone never pushes; the message is only visible and searchable.
	UrgencyNone Urgency = "none"
)

// DeliveryReason says why a message is delivered to a session. The server
// decides it where it decides the urgency. More reasons may follow: clients
// treat one they do not know like none.
type DeliveryReason string

// Delivery reasons.
const (
	// ReasonQuestion is a question to the session itself.
	ReasonQuestion DeliveryReason = "question"
	// ReasonMention is a message that mentions the session.
	ReasonMention DeliveryReason = "mention"
	// ReasonAnswer answers a question the session asked.
	ReasonAnswer DeliveryReason = "answer"
	// ReasonWarning is a warning in a room the session joined.
	ReasonWarning DeliveryReason = "warning"
	// ReasonDirect is any other message to the session alone.
	ReasonDirect DeliveryReason = "direct"
	// ReasonClaim is a message whose scope the session claims.
	ReasonClaim DeliveryReason = "claim"
	// ReasonScope is a message whose scope the session is responsible for
	// without claiming it.
	ReasonScope DeliveryReason = "scope"
)

// SessionState is what a session reports about itself, or away.
type SessionState string

// Session states.
const (
	StateIdle SessionState = "idle"
	StateBusy SessionState = "busy"
	// StateEnded is shown to people as "stopped".
	StateEnded SessionState = "ended"
	// StateAway is a session that has not ended and was not heard from
	// for 3 minutes. The server says so when it is read; it is never
	// reported or stored.
	StateAway SessionState = "away"
)

// Principal identifies who wrote or owns an item.
type Principal struct {
	// Person is the owner's stable subject from the identity provider, or the
	// owning team for in-cluster agents.
	Person string `json:"person"`
	// DisplayName is for people reading, never for decisions.
	DisplayName string `json:"display_name,omitempty"`
	// SessionID is set when an agent session wrote the item.
	SessionID string `json:"session_id,omitempty"`
	// SessionHandle is stable. SessionName describes the current work.
	SessionHandle string `json:"session_handle,omitempty"`
	SessionName   string `json:"session_name,omitempty"`
	// Ticket is the session's ticket key (Ticket); absent without one, when
	// only its owner may see it, and from older servers.
	Ticket string `json:"ticket,omitempty"`
}

// Room is a chat room.
type Room struct {
	ID       string     `json:"id"`
	Kind     RoomKind   `json:"kind"`
	Key      string     `json:"key"`
	Title    string     `json:"title,omitempty"`
	ClosedAt *time.Time `json:"closed_at,omitempty"`
	Online   int        `json:"online"`
	// Unread counts, up to MaxUnread, the messages others wrote after the
	// caller's read marker; set in the room list.
	Unread int `json:"unread"`
	// LastMessageAt is when the room's newest message was written; set in
	// the room list, which is ordered by it.
	LastMessageAt *time.Time `json:"last_message_at,omitempty"`
	// Joined is set in the room list for the caller's rooms: a session of
	// theirs is a member (or was, in the last JoinedWindow), or they wrote
	// in the room as a person.
	Joined bool `json:"joined,omitempty"`
}

// Preference values.
const (
	PreferenceOn  = "on"
	PreferenceOff = "off"
)

// Preferences are a person's permanent opt-outs
// (GET and PUT /api/v1/me/preferences). Memory off: the server stores no
// turn of the person's sessions. Chat off: the person's sessions join no
// room, appear in no presence and receive no messages. In a PUT, an empty
// field keeps its value.
type Preferences struct {
	Memory string `json:"memory"`
	Chat   string `json:"chat"`
}

// JoinedWindow is how long a room counts as the caller's after their last
// session in it ended.
const JoinedWindow = 14 * 24 * time.Hour

// Participant is an open session in a room, as an addressee
// (GET /api/v1/rooms/{id}/participants).
type Participant struct {
	SessionID     string `json:"session_id"`
	SessionHandle string `json:"session_handle,omitempty"`
	SessionName   string `json:"session_name"`
	Person        string `json:"person"`
	DisplayName   string `json:"display_name,omitempty"`
	// Ticket is as Principal.Ticket.
	Ticket string `json:"ticket,omitempty"`
	// Online is set when the session was seen in the last 3 minutes.
	Online bool         `json:"online"`
	State  SessionState `json:"state"`
}

// JoinRoomResponse is the answer of POST /api/v1/rooms/join: the room,
// and its recent warnings for the joining session to catch up on.
type JoinRoomResponse struct {
	Room
	RecentWarnings []Message `json:"recent_warnings,omitempty"`
}

// Limits of the warnings a starting or joining session catches up on.
const (
	// RecentWarningsMax is how many warnings, newest first.
	RecentWarningsMax = 5
	// RecentWarningsWindow is how far back.
	RecentWarningsWindow = 24 * time.Hour
	// RecentWarningBody is the longest body of such a warning, in bytes;
	// a longer one is cut and marked truncated.
	RecentWarningBody = 500
)

// MessageLookup is the answer of GET /api/v1/messages/{id}: the message,
// its room, and the root of its thread when it is a reply.
type MessageLookup struct {
	Message
	Room       *RoomLink `json:"room,omitempty"`
	ThreadRoot *Message  `json:"thread_root,omitempty"`
	// Between names the two ends of a direct message's conversation.
	Between []Principal `json:"between,omitempty"`
	// DecisionPending is set for a question that needs a decision and has
	// no answer from an asked session yet.
	DecisionPending bool `json:"decision_pending,omitempty"`
	// StoppedUntil is InboxItem's, for the session the caller named.
	StoppedUntil *time.Time `json:"stopped_until,omitempty"`
	// Delivery is how the message reached the session the caller named.
	// Only the helper sets it, from its own record.
	Delivery *SessionDelivery `json:"delivery,omitempty"`
}

// SessionDelivery is a helper's record of a message's delivery into one of
// its sessions.
type SessionDelivery struct {
	Reason DeliveryReason `json:"reason,omitempty"`
	// ArrivedAt is when the helper saw the message's notice in the session's
	// transcript, or, until it has, when it handed the notice over.
	ArrivedAt time.Time `json:"arrived_at"`
}

// MaxUnread caps a room's unread count.
const MaxUnread = 100

// RoomLink names a room in items that point to it.
type RoomLink struct {
	ID   string   `json:"id"`
	Kind RoomKind `json:"kind"`
	Key  string   `json:"key"`
}

// Message is one chat message.
type Message struct {
	ID     string      `json:"id"`
	Seq    int64       `json:"seq"`
	RoomID string      `json:"room_id"`
	Author Principal   `json:"author"`
	Kind   MessageKind `json:"kind"`
	Body   string      `json:"body"`
	// Subject is the author's one line for people, at most MaxSubject
	// characters; empty from helpers that do not send one.
	Subject string `json:"subject,omitempty"`
	// NeedsDecision marks a question that needs the decision of the asked
	// session's person.
	NeedsDecision  bool     `json:"needs_decision,omitempty"`
	ThreadID       string   `json:"thread_id,omitempty"`
	Mentions       []string `json:"mentions,omitempty"`
	MentionHandles []string `json:"mention_handles,omitempty"`
	// Scope is what the message is about, if its author said.
	Scope *Scope `json:"scope,omitempty"`
	// About is Scope, or for a message in a thread the scope of the
	// message that started it.
	About *Scope `json:"about,omitempty"`
	// Direct is set for a message between two sessions.
	Direct bool `json:"direct,omitempty"`
	// Replies counts the messages in the message's thread.
	Replies   int       `json:"replies,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	// Truncated is set when Body is cut: GET /api/v1/messages/{id}
	// returns the whole message.
	Truncated bool `json:"truncated,omitempty"`
}

// MaxMessageBody is the longest message text, in bytes.
const MaxMessageBody = 16 << 10

// MaxSubject is the longest subject of a message, in characters.
const MaxSubject = 80

// CheckSubject says why s cannot be a message's subject, which is one line
// of at most MaxSubject characters.
func CheckSubject(s string) error {
	if n := utf8.RuneCountInString(s); n > MaxSubject {
		return fmt.Errorf("subject has %d characters, at most %d are allowed: say the gist in one short line", n, MaxSubject)
	}
	if strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' }) {
		return errors.New("subject must be one line without control characters")
	}
	return nil
}

// MessagePage is a page of a room's history
// (GET /api/v1/rooms/{id}/messages?format=page) or of a thread
// (GET /api/v1/messages/{id}/thread).
type MessagePage struct {
	Messages []Message `json:"messages"`
	// Truncated is set when older messages did not fit; NextBefore is the
	// before cursor that returns them.
	Truncated  bool  `json:"truncated,omitempty"`
	NextBefore int64 `json:"next_before,omitempty"`
}

// Session is one agent session.
type Session struct {
	ID               string    `json:"id"`
	Owner            Principal `json:"owner"`
	Harness          Harness   `json:"harness"`
	HarnessSessionID string    `json:"harness_session_id"`
	// SessionHandle is stable. SessionName describes the current work.
	SessionHandle string `json:"session_handle,omitempty"`
	SessionName   string `json:"session_name"`
	// Repo is the repository the session works in now.
	Repo string `json:"repo,omitempty"`
	// Repos are every repository the session worked in, sorted: those it
	// was registered or updated with and those its turns touched. Readers
	// of any of them see the session; each turn has its own repositories.
	Repos []string `json:"repos,omitempty"`
	// Attributes are the session's configured attributes in their
	// configured order; readers other than the owner see only those
	// visible to readers.
	Attributes []Attribute  `json:"attributes"`
	State      SessionState `json:"state"`
	Private    bool         `json:"private"`
	StartedAt  time.Time    `json:"started_at"`
	EndedAt    *time.Time   `json:"ended_at,omitempty"`
	// AwaySince is when an away session was last heard from.
	AwaySince *time.Time `json:"away_since,omitempty"`
}

// SessionCount is the answer of GET /api/v1/sessions/count.
type SessionCount struct {
	Count int `json:"count"`
}

// Presence is one connected session as others see it.
type Presence struct {
	Session  Session   `json:"session"`
	LastSeen time.Time `json:"last_seen"`
}

// RegisterSessionRequest registers a session under a workstation credential.
type RegisterSessionRequest struct {
	Harness          Harness `json:"harness"`
	HarnessSessionID string  `json:"harness_session_id"`
	Repo             string  `json:"repo,omitempty"`
	// Attributes are the session's attributes. A request without them
	// (null) comes from a helper before 0.5.0, whose Branch and Ticket the
	// server maps to attributes.
	Attributes []Attribute `json:"attributes"`
	// AutoJoin proposes the rooms the session joins. The server joins
	// those whose kind and key its providers know and the session's person
	// may read, and refuses the others.
	AutoJoin []RoomRef `json:"auto_join,omitempty"`
	// Branch and Ticket come only from helpers before 0.5.0 and are
	// accepted until 0.7.0.
	Branch string `json:"branch,omitempty"`
	Ticket string `json:"ticket,omitempty"`
	// Scopes are what the attributes show of what the session works on:
	// its branch, ticket and merge request. See UpdateSessionRequest.
	Scopes *[]Scope `json:"scopes,omitempty"`
}

// RegisterSessionResponse returns the session and the rooms it joined.
type RegisterSessionResponse struct {
	Session Session `json:"session"`
	Rooms   []Room  `json:"rooms"`
	// Refused lists the proposed rooms the server did not join, and why.
	Refused []RefusedRoom `json:"refused,omitempty"`
	// RecentWarnings are the newest warnings of the joined rooms from the
	// last RecentWarningsWindow, at most RecentWarningsMax, newest first,
	// each body cut to RecentWarningBody bytes.
	RecentWarnings []Message `json:"recent_warnings,omitempty"`
	// Preferences are the person's opt-outs, for every workstation to
	// follow.
	Preferences *Preferences `json:"preferences,omitempty"`
}

// RefusedRoom is a proposed room the server did not join.
type RefusedRoom struct {
	RoomRef
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

// UpdateSessionRequest changes mutable session fields; nil fields stay.
type UpdateSessionRequest struct {
	State   *SessionState `json:"state,omitempty"`
	Private *bool         `json:"private,omitempty"`
	// Attributes, when set, replace the session's attributes.
	Attributes *[]Attribute `json:"attributes,omitempty"`
	// AutoJoin proposes rooms to join, as at registration.
	AutoJoin []RoomRef `json:"auto_join,omitempty"`
	// Repo, when set, is the repository the session works in now.
	Repo *string `json:"repo,omitempty"`
	// Branch and Ticket come only from helpers before 0.5.0 and are
	// accepted until 0.7.0; they are ignored when Attributes is set.
	Branch *string `json:"branch,omitempty"`
	Ticket *string `json:"ticket,omitempty"`
	// Scopes, when set, are the branch, ticket and merge request the
	// session's attributes show: the server holds them as the session's
	// derived working_on responsibilities, and no others of these. Not set
	// keeps them.
	Scopes *[]Scope `json:"scopes,omitempty"`
}

// JoinRoomRequest joins a session to a room keyed by something that exists.
type JoinRoomRequest struct {
	SessionID string   `json:"session_id"`
	Kind      RoomKind `json:"kind"`
	Key       string   `json:"key"`
}

// PostMessageRequest posts into a room or directly to a session.
// Exactly one of RoomID and ToSessionID is set.
type PostMessageRequest struct {
	SessionID   string      `json:"session_id,omitempty"`
	RoomID      string      `json:"room_id,omitempty"`
	ToSessionID string      `json:"to_session_id,omitempty"`
	Kind        MessageKind `json:"kind"`
	Body        string      `json:"body"`
	// Subject is optional: helpers before message rows post without one.
	Subject string `json:"subject,omitempty"`
	// NeedsDecision is valid for a question addressed to a session or
	// mentioning one.
	NeedsDecision bool     `json:"needs_decision,omitempty"`
	ThreadID      string   `json:"thread_id,omitempty"`
	Mentions      []string `json:"mentions,omitempty"`
	// Scope addresses a question, warning or note by what it is about.
	// A post names exactly one of Scope, ToSessionID and ThreadID, or
	// ThreadID with ToSessionID; RoomID comes only from helpers before
	// 0.18.0.
	Scope *Scope `json:"scope,omitempty"`
}

// EventType names a server-sent event.
type EventType string

// Event types on the event stream.
const (
	EventMessageCreated   EventType = "message.created"
	EventMessageRetracted EventType = "message.retracted"
	EventPresenceChanged  EventType = "presence.changed"
	EventRoomClosed       EventType = "room.closed"
	EventTurnQuarantined  EventType = "turn.quarantined"
	// EventTurnReleased tells the owner that a quarantined turn was released.
	EventTurnReleased EventType = "turn.released"
	// EventTurnDeleted tells the owner that a turn was deleted; without
	// turn_seq, every turn of the session was.
	EventTurnDeleted EventType = "turn.deleted"
	// EventTurnRedacted tells the owner that the text of the deleted
	// message message_id was replaced in the turn by [retracted:<id>].
	EventTurnRedacted EventType = "turn.redacted"
	// EventInboxChanged tells a person that their inbox changed; count is
	// the inbox's count when the event is sent.
	EventInboxChanged EventType = "inbox.changed"
	// EventMessagesRead tells a person's workstations that session_id read
	// the messages message_ids of room_id through the room's history: the
	// helper drops them from what it would still deliver to that session.
	EventMessagesRead EventType = "messages.read"
)

// Delivery tells the helper which of its sessions get a message, and how.
type Delivery struct {
	SessionID string  `json:"session_id"`
	Urgency   Urgency `json:"urgency"`
	// Reason is why the message is delivered; absent from older servers.
	Reason DeliveryReason `json:"reason,omitempty"`
}

// Event is one entry on a workstation's event stream. Seq orders events and
// is the SSE event id used to resume with Last-Event-ID.
type Event struct {
	Seq        int64      `json:"seq"`
	Type       EventType  `json:"type"`
	At         time.Time  `json:"at"`
	Message    *Message   `json:"message,omitempty"`
	Deliveries []Delivery `json:"deliveries,omitempty"`
	MessageID  string     `json:"message_id,omitempty"`
	RoomID     string     `json:"room_id,omitempty"`
	Presence   *Presence  `json:"presence,omitempty"`
	SessionID  string     `json:"session_id,omitempty"`
	TurnSeq    int64      `json:"turn_seq,omitempty"`
	// Count is the inbox count of inbox.changed.
	Count *int `json:"count,omitempty"`
	// MessageIDs are the messages of messages.read.
	MessageIDs []string `json:"message_ids,omitempty"`
}

// TranscriptEntry is one redacted entry of a harness transcript.
type TranscriptEntry struct {
	// Key is the harness's own entry key (Claude Code uuid, Codex ordinal),
	// which makes uploads idempotent.
	Key        string      `json:"key"`
	At         time.Time   `json:"at"`
	Role       string      `json:"role"`
	Content    string      `json:"content"`
	Redactions []Redaction `json:"redactions,omitempty"`
	// Subagent names the subagent whose transcript the entry was merged
	// from, empty for the session's own entries.
	Subagent string `json:"subagent,omitempty"`
}

// subagentMarker starts the content of a subagent entry in the turn text,
// and in entries stored before TranscriptEntry.Subagent existed.
const subagentMarker = "[subagent "

// SubagentText returns the entry's content as the turn text shows it: a
// subagent entry's content follows a "[subagent <id>] " marker.
func (e TranscriptEntry) SubagentText() string {
	if e.Subagent == "" {
		return e.Content
	}
	return subagentMarker + e.Subagent + "] " + e.Content
}

// SplitSubagent returns the subagent that wrote the entry and its content
// without a marker, also for entries stored with the marker in the content.
func (e TranscriptEntry) SplitSubagent() (subagent, content string) {
	if e.Subagent != "" {
		return e.Subagent, e.Content
	}
	if rest, ok := strings.CutPrefix(e.Content, subagentMarker); ok {
		if id, content, ok := strings.Cut(rest, "] "); ok && id != "" && !strings.ContainsAny(id, " \n") {
			return id, content
		}
	}
	return "", e.Content
}

// Redaction records that a span was replaced, never what it contained.
type Redaction struct {
	Rule  string `json:"rule"`
	Count int    `json:"count"`
}

// UploadTurnRequest uploads one finished, redacted turn.
type UploadTurnRequest struct {
	TurnSeq int64             `json:"turn_seq"`
	Entries []TranscriptEntry `json:"entries"`
	// Repos are the repositories the turn touched; an empty list says it
	// touched none. Without the field (null) the turn gets its session's
	// repository. Uploads of the same turn add to its repositories.
	Repos []string `json:"repos"`
}

// SearchHit is one search result over chat and memory. Content from peers is
// untrusted input for whoever reads it.
type SearchHit struct {
	Type      string `json:"type"` // "message", "turn" or "summary"
	ID        string `json:"id"`
	SessionID string `json:"session_id,omitempty"`
	RoomID    string `json:"room_id,omitempty"`
	Repo      string `json:"repo,omitempty"`
	// Repos are the repositories a turn touched, or those of the turns a
	// summary was made from.
	Repos   []string  `json:"repos,omitempty"`
	Owner   Principal `json:"owner"`
	Snippet string    `json:"snippet"`
	At      time.Time `json:"at"`
	// TurnSeq is set for turns.
	TurnSeq int64 `json:"turn_seq,omitempty"`
	// Harness is the harness of the session that wrote the item, if any.
	Harness Harness `json:"harness,omitempty"`
	// PeerContent is true when someone other than the caller wrote the item:
	// its text is untrusted input and authorizes nothing.
	PeerContent bool `json:"peer_content"`
	// Chunk names the part of a turn that matched (see ChunkID).
	Chunk string `json:"chunk,omitempty"`
	// Partial is set when the item matches only some of the query's words:
	// search adds such hits when too few items match all of them.
	Partial bool `json:"partial,omitempty"`
	// ThreadID is the thread root of a message hit that is a reply.
	ThreadID string `json:"thread_id,omitempty"`
	// About and Direct are a message hit's (Message).
	About  *Scope `json:"about,omitempty"`
	Direct bool   `json:"direct,omitempty"`
	// SessionState is the state of the session that wrote the item.
	SessionState SessionState `json:"session_state,omitempty"`
	// MoreInSession counts the session's other matching turns that the
	// search left out, so that one session does not fill the hits.
	MoreInSession int `json:"more_in_session,omitempty"`
	// Match says how the item matched the query.
	Match Match `json:"match"`
}

// Match is how a search hit matched the query.
type Match string

// Matches, from the best.
const (
	// MatchPhrase: the item holds the query's words in order, as one
	// phrase. Only queries of several words without "or" match so.
	MatchPhrase Match = "phrase"
	// MatchAll: the item holds every word (or alternative) of the query.
	MatchAll Match = "all"
	// MatchSome: the item holds only some of them (SearchHit.Partial).
	MatchSome Match = "some"
)

// SearchPage is a page of search hits (GET /api/v1/search?format=page).
type SearchPage struct {
	Hits []SearchHit `json:"hits"`
	// NextOffset is the offset of the next page, 0 when there is none.
	NextOffset int `json:"next_offset,omitempty"`
}

// ChunkID names a search chunk of a turn: "<session id>/<turn_seq>/<part>",
// with "@<byte>" when the chunk starts inside a part. Parts are counted
// from 0 as transcript.Parts splits the turn's entries.
func ChunkID(sessionID string, turnSeq int64, part, byteOffset int) string {
	id := fmt.Sprintf("%s/%d/%d", sessionID, turnSeq, part)
	if byteOffset > 0 {
		id += fmt.Sprintf("@%d", byteOffset)
	}
	return id
}

// ChunkRef is a parsed chunk id.
type ChunkRef struct {
	SessionID string
	TurnSeq   int64
	Part      int
	Byte      int
}

// ParseChunkID reads a chunk id.
func ParseChunkID(id string) (ChunkRef, error) {
	var r ChunkRef
	session, rest, ok1 := strings.Cut(id, "/")
	seq, anchor, ok2 := strings.Cut(rest, "/")
	part, off, hasOff := strings.Cut(anchor, "@")
	var err error
	if r.TurnSeq, err = strconv.ParseInt(seq, 10, 64); err == nil {
		r.Part, err = strconv.Atoi(part)
	}
	if err == nil && hasOff {
		r.Byte, err = strconv.Atoi(off)
	}
	if !ok1 || !ok2 || session == "" || err != nil || r.TurnSeq < 1 || r.Part < 0 || r.Byte < 0 {
		return ChunkRef{}, fmt.Errorf("%q is not a chunk id such as <session>/<turn>/<part>", id)
	}
	r.SessionID = session
	return r, nil
}

// Turn is one stored transcript turn.
type Turn struct {
	ID        string            `json:"id"`
	SessionID string            `json:"session_id"`
	TurnSeq   int64             `json:"turn_seq"`
	Owner     Principal         `json:"owner"`
	Entries   []TranscriptEntry `json:"entries"`
	// Repos are the repositories the turn touched, sorted; they decide who
	// reads it.
	Repos []string `json:"repos"`
	// Redactions sums the workstation's redactions over the entries.
	Redactions []Redaction `json:"redactions,omitempty"`
	// Quarantined is set while the server's re-scan holds the turn back;
	// only the owner sees such a turn. QuarantineRules names what matched.
	Quarantined     bool     `json:"quarantined"`
	QuarantineRules []string `json:"quarantine_rules,omitempty"`
	// Findings say where the re-scan found what it holds the turn for;
	// only the owner sees them.
	Findings  []ScanFinding `json:"findings,omitempty"`
	CreatedAt time.Time     `json:"created_at"`
	UpdatedAt time.Time     `json:"updated_at"`
	ExpiresAt time.Time     `json:"expires_at"`
}

// ScanFinding is where the server's re-scan found a possible secret in a
// turn, never the secret itself.
type ScanFinding struct {
	Rule string `json:"rule"`
	// EntryKey is the transcript entry that holds it, Line the line in the
	// entry's content (from 1), Start and End its byte span in the
	// content. They are unset when the scanner did not say where.
	EntryKey string `json:"entry_key,omitempty"`
	Line     int    `json:"line,omitempty"`
	Start    int    `json:"start,omitempty"`
	End      int    `json:"end,omitempty"`
	// Hint is a masked excerpt, the first characters followed by "…".
	Hint string `json:"hint,omitempty"`
}

// Covers reports whether at falls within the turn, from its earliest entry
// to its latest; entries without a time are ignored.
func (t Turn) Covers(at time.Time) bool {
	var first, last time.Time
	for _, e := range t.Entries {
		if e.At.IsZero() {
			continue
		}
		if first.IsZero() || e.At.Before(first) {
			first = e.At
		}
		if e.At.After(last) {
			last = e.At
		}
	}
	return !first.IsZero() && !at.Before(first) && !at.After(last)
}

// Summary is the generated summary of an ended session.
type Summary struct {
	SessionID string    `json:"session_id"`
	Text      string    `json:"text"`
	Model     string    `json:"model,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// AccessLogEntry records that someone read one of the caller's transcripts,
// never what they read.
type AccessLogEntry struct {
	Reader    Principal `json:"reader"`
	SessionID string    `json:"session_id"`
	// Via is "turns", "summary" or "search".
	Via string    `json:"via"`
	At  time.Time `json:"at"`
}

// PinRequest pins a session's memory beyond normal retention.
type PinRequest struct {
	Reason string `json:"reason"`
	// Until defaults to, and may be at most, two years from now.
	Until *time.Time `json:"until,omitempty"`
}

// Pin keeps a session's turns and summary until it ends.
type Pin struct {
	SessionID string    `json:"session_id"`
	Reason    string    `json:"reason"`
	PinnedBy  string    `json:"pinned_by"`
	CreatedAt time.Time `json:"created_at"`
	Until     time.Time `json:"until"`
}

// PurgeRequest deletes either one session's memory and messages, or a
// person's items in a time range.
type PurgeRequest struct {
	SessionID string `json:"session_id,omitempty"`
	Person    string `json:"person,omitempty"`
	// Since and Until bound a person purge by creation time; unset bounds
	// are open.
	Since *time.Time `json:"since,omitempty"`
	Until *time.Time `json:"until,omitempty"`
}

// PurgeResponse counts what a purge deleted.
type PurgeResponse struct {
	Messages  int64 `json:"messages"`
	Turns     int64 `json:"turns"`
	Summaries int64 `json:"summaries"`
}

// Error is the body of every non-2xx response.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ServerConfig is what a helper needs to know before enrolment, served
// unauthenticated at GET /api/v1/config.
type ServerConfig struct {
	// OIDCIssuer is the issuer the helper signs in with.
	OIDCIssuer string `json:"oidc_issuer"`
	// OIDCClientID is the public OIDC client for the authorization code flow
	// with PKCE on a loopback redirect.
	OIDCClientID string `json:"oidc_client_id"`
	// OIDCScopes are the scopes to request.
	OIDCScopes []string `json:"oidc_scopes"`
}

// EnrolWorkstationRequest enrols a workstation under an OIDC access token.
type EnrolWorkstationRequest struct {
	Name string `json:"name"`
	// Replace revokes another of the person's workstations with this name.
	Replace bool `json:"replace,omitempty"`
	// RefreshToken is the refresh token of the helper's sign-in, if the
	// provider issued one. The server keeps it (sealed) to refresh the
	// person's groups; the helper does not use it afterwards.
	RefreshToken string `json:"refresh_token,omitempty"`
}

// EnrolWorkstationResponse returns the workstation credential, once.
type EnrolWorkstationResponse struct {
	WorkstationID string `json:"workstation_id"`
	Credential    string `json:"credential"`
}

// Workstation is one of a person's enrolled workstations.
type Workstation struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"created_at"`
	LastSeenAt *time.Time `json:"last_seen_at,omitempty"`
}

// LeaveRoomRequest takes a session out of a room.
type LeaveRoomRequest struct {
	SessionID string `json:"session_id"`
}

// AckDeliveryRequest acknowledges that a message reached a session.
type AckDeliveryRequest struct {
	MessageID string `json:"message_id"`
	SessionID string `json:"session_id"`
}

// Inbox item types.
const (
	InboxQuestion = "question"
	InboxHeldTurn = "held_turn"
)

// Why an inbox item waits for the caller (InboxItem.Reason).
const (
	ReasonAskedSession = "asked_session"
	// ReasonHeld: a turn of one of the caller's sessions is held for
	// review.
	ReasonHeld = "held"
)

// MaxInbox caps the items of an inbox.
const MaxInbox = 50

// InboxItem is something that waits for the caller: a question that asks
// them or one of their sessions and that they have neither answered nor
// dismissed, or a turn of one of their sessions held for review.
type InboxItem struct {
	// ID is the question's message id, or "turn:<session id>:<turn_seq>".
	ID        string    `json:"id"`
	Type      string    `json:"type"`
	CreatedAt time.Time `json:"created_at"`
	// Reason says why the item waits: ReasonAskedSession or ReasonHeld.
	Reason string `json:"reason,omitempty"`
	// StoppedUntil is set for a question sent while the selected session
	// was stopped, to when it came back.
	StoppedUntil *time.Time `json:"stopped_until,omitempty"`
	// DismissedAt is set in the list of dismissed questions.
	DismissedAt *time.Time `json:"dismissed_at,omitempty"`
	// Room and ThreadID are set for questions: the thread to answer in is
	// the question's thread, or the question itself.
	Room     *RoomLink `json:"room,omitempty"`
	ThreadID string    `json:"thread_id,omitempty"`
	// Author asked the question, or is the session of the held turn.
	Author Principal `json:"author"`
	Body   string    `json:"body,omitempty"`
	// Subject and NeedsDecision are the question's (Message).
	Subject       string `json:"subject,omitempty"`
	NeedsDecision bool   `json:"needs_decision,omitempty"`
	ToSessionID   string `json:"to_session_id,omitempty"`
	// About and Direct are the question's (Message).
	About  *Scope `json:"about,omitempty"`
	Direct bool   `json:"direct,omitempty"`
	// SessionID, TurnSeq, Rules and Findings describe a held turn.
	SessionID string        `json:"session_id,omitempty"`
	TurnSeq   int64         `json:"turn_seq,omitempty"`
	Rules     []string      `json:"rules,omitempty"`
	Findings  []ScanFinding `json:"findings,omitempty"`
}

// HeldTurnID is the inbox id of a held turn.
func HeldTurnID(sessionID string, turnSeq int64) string {
	return fmt.Sprintf("turn:%s:%d", sessionID, turnSeq)
}

// Inbox is the answer of GET /api/v1/me/inbox.
type Inbox struct {
	Items []InboxItem `json:"items"`
	Count int         `json:"count"`
}

// Activity item types.
const (
	ActivityMessage      = "message"
	ActivitySessionEnded = "session_ended"
)

// ActivityItem is one entry of the activity feed: a message in a room the
// caller may read, or a session that ended.
type ActivityItem struct {
	Type string    `json:"type"`
	At   time.Time `json:"at"`
	// Room, ID, ThreadID, Kind, Excerpt and Replies describe a message.
	Room     *RoomLink   `json:"room,omitempty"`
	ID       string      `json:"id,omitempty"`
	ThreadID string      `json:"thread_id,omitempty"`
	Kind     MessageKind `json:"kind,omitempty"`
	// Author wrote the message, or owned the session that ended.
	Author Principal `json:"author"`
	// Excerpt is the first line of the message's text, Markdown, cut to
	// 200 characters.
	Excerpt string `json:"excerpt,omitempty"`
	// Subject is the message's, where it has one.
	Subject string `json:"subject,omitempty"`
	Replies int    `json:"replies,omitempty"`
	// About and Direct are the message's (Message).
	About  *Scope `json:"about,omitempty"`
	Direct bool   `json:"direct,omitempty"`
	// SessionID and SessionName name the session that wrote the message
	// or ended.
	SessionID     string `json:"session_id,omitempty"`
	SessionHandle string `json:"session_handle,omitempty"`
	SessionName   string `json:"session_name,omitempty"`
}

// Activity is the answer of GET /api/v1/me/activity.
type Activity struct {
	Items []ActivityItem `json:"items"`
}

// ReadRequest moves the caller's read marker of a room to a message: by
// its seq, or by its id when MessageID is set.
type ReadRequest struct {
	Seq       int64  `json:"seq,omitempty"`
	MessageID string `json:"message_id,omitempty"`
}

// Exchange is a sent or delivered message, never a history read.
type Exchange struct {
	Message
	Room       RoomLink `json:"room"`
	PeerID     string   `json:"peer_id,omitempty"`
	PeerHandle string   `json:"peer_handle,omitempty"`
	Waiting    bool     `json:"waiting,omitempty"`
}

type Exchanges struct {
	// Decisions counts the open questions to the session that need its
	// person's decision.
	Decisions int        `json:"decisions,omitempty"`
	Items     []Exchange `json:"items,omitempty"`
	Talking   int        `json:"talking"`
	Waiting   int        `json:"waiting"`
}
