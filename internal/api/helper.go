package api

import "time"

// Wire types of the helper API, which the hook commands, the MCP server and
// the Claude Code mod use on the workstation helper's Unix socket.

// HelperRegisterRequest is what a SessionStart hook tells the helper about a
// session (POST /v1/sessions).
type HelperRegisterRequest struct {
	Harness          Harness `json:"harness"`
	HarnessSessionID string  `json:"harness_session_id"`
	TranscriptPath   string  `json:"transcript_path,omitempty"`
	Cwd              string  `json:"cwd,omitempty"`
	// PID is the harness process that runs the session; the helper ends the
	// session when that process exits.
	PID int `json:"pid,omitempty"`
	// InboxSocket and InboxToken are Claude Code's inbox socket and token,
	// from CLAUDE_CODE_MESSAGING_SOCKET and CLAUDE_CODE_MESSAGING_TOKEN.
	InboxSocket string `json:"inbox_socket,omitempty"`
	InboxToken  string `json:"inbox_token,omitempty"`
}

// HelperPrivateRequest makes a session private or public again.
type HelperPrivateRequest struct {
	Private bool `json:"private"`
}

// HelperShutdownRequest asks an older helper to hand over to the caller's
// release (POST /v1/shutdown).
type HelperShutdownRequest struct {
	Version string `json:"version"`
}

// HelperStateRequest reports a session's state from a hook
// (POST /v1/sessions/{harness_session_id}/state).
type HelperStateRequest struct {
	State SessionState `json:"state"`
}

// HelperWorkingOnRequest sets what the session's agent says it works on
// (POST /v1/sessions/{harness_session_id}/working-on); "" clears it.
type HelperWorkingOnRequest struct {
	Text string `json:"text"`
}

// HelperClaims are the claims barcamp_working_on made for a session, by
// responsibility id with when each was declared, which the helper keeps
// with the session (GET and PUT /v1/sessions/{harness_session_id}/claims).
// One declared again since is no longer the tool's to release.
type HelperClaims struct {
	Claims map[string]time.Time `json:"claims"`
}

// HelperWorkingOnResponse is the text the helper kept, cleaned
// (CleanWorkingOn); "" when it was cleared. Text longer than MaxWorkingOn
// answers 400 too_long and keeps what was set before.
type HelperWorkingOnResponse struct {
	Text string `json:"text"`
}

// HelperPromptResponse answers a prompt hook
// (POST /v1/sessions/{harness_session_id}/prompt): one line of context for
// the agent and one the harness shows the person, or "" for none.
type HelperPromptResponse struct {
	Text   string `json:"text,omitempty"`
	Notice string `json:"notice,omitempty"`
}

// Turn boundary events a hook reports.
const (
	BoundaryPostToolUse = "post-tool-use"
	BoundaryStop        = "stop"
)

// HelperBoundaryRequest tells the helper that a session reached a turn
// boundary (POST /v1/sessions/{harness_session_id}/boundary).
type HelperBoundaryRequest struct {
	Event string `json:"event"`
}

// HelperBoundaryResponse carries the framed peer messages the hook hands to
// the harness. Text is empty when nothing waits.
type HelperBoundaryResponse struct {
	Text       string   `json:"text"`
	MessageIDs []string `json:"message_ids,omitempty"`
}

// HelperSession is the helper's view of one of its sessions
// (GET /v1/sessions/resolve).
type HelperSession struct {
	SessionHandle    string       `json:"session_handle,omitempty"`
	Harness          Harness      `json:"harness"`
	HarnessSessionID string       `json:"harness_session_id"`
	SessionID        string       `json:"session_id,omitempty"`
	Repo             string       `json:"repo,omitempty"`
	Attributes       []Attribute  `json:"attributes"`
	State            SessionState `json:"state"`
	Private          bool         `json:"private"`
	// Ambiguous is set when the caller's process runs several sessions and
	// the helper picked the one whose hook ran last.
	Ambiguous bool `json:"ambiguous,omitempty"`
}

// HelperTouchRequest reports what a tool call is about to change
// (POST /v1/sessions/{harness_session_id}/touch): the files it edits,
// absolute or relative to Cwd, or with Publish a push or merge run in Cwd.
// Scopes instead names what the session declared it takes on, to be told
// what is pinned there; nothing is recorded for them.
type HelperTouchRequest struct {
	Cwd     string   `json:"cwd,omitempty"`
	Paths   []string `json:"paths,omitempty"`
	Publish bool     `json:"publish,omitempty"`
	Scopes  []Scope  `json:"scopes,omitempty"`
}

// HelperScopesRequest asks the helper to check scopes against the session's
// checkouts before they are used
// (POST /v1/sessions/{harness_session_id}/scopes). New says that paths which
// don't exist are files about to be created.
type HelperScopesRequest struct {
	Scopes []Scope `json:"scopes"`
	New    bool    `json:"new,omitempty"`
}

// HelperScopesResponse holds one checked scope per scope asked for.
type HelperScopesResponse struct {
	Scopes []CheckedScope `json:"scopes"`
}

// CheckedScope is a scope as the workstation knows it. A path of a
// repository checked out for the session is relative to the repository's
// root, spelled as the file system has it.
type CheckedScope struct {
	Scope Scope `json:"scope"`
	// CheckedOut is set when the scope's repository is checked out for the
	// session.
	CheckedOut bool `json:"checked_out,omitempty"`
	// Missing is set for a path that the checkout does not have.
	Missing bool `json:"missing,omitempty"`
	// Local is set for a branch that the checkout has.
	Local bool `json:"local,omitempty"`
	// Closest is the path or local branch a missing one may misspell.
	Closest string `json:"closest,omitempty"`
	// Note says how the path was read, where that may not be obvious.
	Note string `json:"note,omitempty"`
	// Problem says why the path is refused whatever else is known.
	Problem string `json:"problem,omitempty"`
}

// HelperTouchResponse carries what the agent is told before the call: the
// claims of others and pinned messages, each once, "" when there is nothing
// or the server has not answered in time.
type HelperTouchResponse struct {
	Text string `json:"text,omitempty"`
}

// Turn states of HelperTurn.
const (
	TurnPending     = "pending"
	TurnHeld        = "held"
	TurnUploading   = "uploading"
	TurnUploaded    = "uploaded"
	TurnFailed      = "failed"
	TurnQuarantined = "quarantined"
)

// HelperTurn is one captured turn of a session
// (GET /v1/turns/{harness_session_id}).
type HelperTurn struct {
	TurnSeq         int64     `json:"turn_seq"`
	State           string    `json:"state"`
	At              time.Time `json:"at"`
	UploadInSeconds int       `json:"upload_in_seconds,omitempty"`
	Preview         string    `json:"preview,omitempty"`
}

// HelperEnrolRequest asks the helper to sign the workstation in to a server
// (POST /v1/enrol). Name defaults to the host name; Replace replaces an
// enrolment with another server and a workstation of the same name.
type HelperEnrolRequest struct {
	Server  string `json:"server"`
	Name    string `json:"name,omitempty"`
	Replace bool   `json:"replace,omitempty"`
}

// EnrolState is the workstation's enrolment state.
type EnrolState string

// Enrolment states.
const (
	EnrolNone    EnrolState = "not_enrolled"
	EnrolRunning EnrolState = "enrolling"
	EnrolDone    EnrolState = "enrolled"
	EnrolFailed  EnrolState = "failed"
)

// EnrolStatus is the answer of GET and POST /v1/enrol and the enrolment
// part of the status object. SignInURL is the page the browser was sent
// to while enrolling; Error is why the last sign-in failed.
type EnrolStatus struct {
	State     EnrolState `json:"state"`
	Server    string     `json:"server,omitempty"`
	SignInURL string     `json:"sign_in_url,omitempty"`
	Error     string     `json:"error,omitempty"`
}

// Status is what the Claude Code mod and the Codex statusline provider show
// (GET /v1/status).
type Status struct {
	SessionHandle string `json:"session_handle,omitempty"`
	// SessionTicket is the session's ticket key (Ticket).
	SessionTicket string `json:"session_ticket,omitempty"`
	// SubtitleLimit is MaxWorkingOn when an attribute shows what the session
	// works on, so that the Claude Code mod refuses a longer /rename.
	SubtitleLimit int    `json:"subtitle_limit,omitempty"`
	Talking       int    `json:"talking"`
	Waiting       int    `json:"waiting"`
	Connected     bool   `json:"connected"`
	Server        string `json:"server"`
	SessionID     string `json:"session_id"`
	// Rooms are the session's rooms, kept for clients before 0.18.0.
	Rooms []StatusRoom `json:"rooms"`
	// Places are the repository and the ticket the session works in, with
	// who is online there.
	Places []StatusPlace `json:"places,omitempty"`
	// Online is the most sessions online at one of the places.
	Online    int          `json:"online"`
	Memory    MemoryStatus `json:"memory"`
	Enrolment EnrolStatus  `json:"enrolment"`
	// ForYou counts what waits for the session: questions that ask it and
	// the person's held turns (GET /v1/inbox?session=). Without a session
	// it counts the person's whole inbox.
	ForYou int `json:"for_you"`
	// HeldTurns counts the held turns among ForYou, so that a status line
	// can show questions for the person (ForYou - HeldTurns) apart from
	// turns to review.
	HeldTurns int `json:"held_turns,omitempty"`
	// Decisions counts the questions to the session that need the person's
	// decision (Exchanges.Decisions).
	Decisions int `json:"decisions,omitempty"`
	// Preferences are the person's opt-outs as the server last told them
	// (RegisterSessionResponse.Preferences, GET /api/v1/me/preferences).
	Preferences *Preferences `json:"preferences,omitempty"`
}

// StatusPlace is where a session works: its repository (ScopeRepo, keyed by
// its path) or its ticket (ScopeTicket, keyed by the ticket's key).
type StatusPlace struct {
	Kind ScopeKind `json:"kind"`
	Key  string    `json:"key"`
	// Online counts the sessions online there; 0 while the helper does not
	// know.
	Online int `json:"online"`
}

// StatusRoom is one joined room in the status object, kept for clients
// before 0.18.0.
type StatusRoom struct {
	ID     string   `json:"id"`
	Kind   RoomKind `json:"kind"`
	Key    string   `json:"key"`
	Online int      `json:"online"`
}

// MemoryState is the session memory state in the status object.
type MemoryState string

// Memory states.
const (
	MemoryPending     MemoryState = "pending"
	MemoryUploading   MemoryState = "uploading"
	MemoryOK          MemoryState = "ok"
	MemoryFailed      MemoryState = "failed"
	MemoryQuarantined MemoryState = "quarantined"
	MemoryPrivate     MemoryState = "private"
	MemoryOff         MemoryState = "off"
)

// MemoryStatus is the memory part of the status object.
type MemoryStatus struct {
	State            MemoryState `json:"state"`
	PendingTurn      int64       `json:"pending_turn"`
	UploadInSeconds  int         `json:"upload_in_seconds"`
	Queued           int         `json:"queued"`
	LastUpload       *time.Time  `json:"last_upload"`
	QuarantinedTurns []int64     `json:"quarantined_turns"`
	// Warning says that queued turns approach the harness's local
	// transcript cleanup period; empty otherwise.
	Warning string `json:"warning,omitempty"`
}
