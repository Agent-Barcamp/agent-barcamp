package api

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ScopeKind types what a scope names.
type ScopeKind string

// Scope kinds. Which of them a server takes is configuration.
const (
	ScopePath         ScopeKind = "path"
	ScopeTicket       ScopeKind = "ticket"
	ScopeBranch       ScopeKind = "branch"
	ScopeMergeRequest ScopeKind = "merge_request"
	ScopeAlert        ScopeKind = "alert"
	ScopeIncident     ScopeKind = "incident"
	// ScopeRepo is a repository as a whole: what is about anything in it
	// covers it, and it covers that.
	ScopeRepo ScopeKind = "repo"
)

// ScopeKinds are every known scope kind.
var ScopeKinds = []ScopeKind{ScopePath, ScopeTicket, ScopeBranch, ScopeMergeRequest, ScopeAlert, ScopeIncident, ScopeRepo}

// InRepo reports whether scopes of the kind belong to a repository, whose
// readers see them.
func (k ScopeKind) InRepo() bool {
	return k == ScopePath || k == ScopeBranch || k == ScopeMergeRequest || k == ScopeRepo
}

// Scope names what a responsibility or a message is about.
type Scope struct {
	Kind ScopeKind `json:"kind"`
	// Repo is the repository of a path, branch, merge_request or repo, and
	// empty for the other kinds.
	Repo string `json:"repo,omitempty"`
	// Key is the path below the repository's root, the ticket key, the
	// branch name, the merge request's number or the alert's or incident's
	// identifier; empty for a repo.
	Key string `json:"key"`
}

// Limits of scopes and responsibilities.
const (
	MaxScopeKey  = 400 // bytes
	MaxScopeRepo = 300 // bytes
	// MaxScopes is how many scopes one request names.
	MaxScopes = 50
	// MaxResponsibilities is how many a session holds. Past it the oldest
	// derived ones go.
	MaxResponsibilities = 200
	// MaxScopeNotices bounds the notices, and MaxScopeClaims the claims, of
	// one touch or lookup answer.
	MaxScopeNotices = 20
	MaxScopeClaims  = 50
)

// Normalize returns the scope in the form it is stored and matched in, or
// why it is not one. A path is relative to its repository's root, without
// "." and ".." segments; a trailing slash is dropped, as a path covers
// itself and everything below it. A merge request is its number, with a
// leading "!" dropped.
func (s Scope) Normalize() (Scope, error) {
	if !slices.Contains(ScopeKinds, s.Kind) {
		return s, fmt.Errorf("unknown scope kind %q", s.Kind)
	}
	s.Repo = strings.Trim(strings.TrimSpace(s.Repo), "/")
	switch {
	case s.Kind.InRepo() && s.Repo == "":
		return s, fmt.Errorf("a %s scope needs a repo", s.Kind)
	case !s.Kind.InRepo() && s.Repo != "":
		return s, fmt.Errorf("a %s scope takes no repo", s.Kind)
	case len(s.Repo) > MaxScopeRepo || !printable(s.Repo):
		return s, fmt.Errorf("repo must be one line of at most %d bytes", MaxScopeRepo)
	}
	if s.Kind != ScopePath {
		s.Key = strings.TrimSpace(s.Key)
	}
	if len(s.Key) > MaxScopeKey || !printable(s.Key) {
		return s, fmt.Errorf("key must be one line of at most %d bytes", MaxScopeKey)
	}
	switch s.Kind {
	case ScopePath:
		s.Key = strings.TrimSuffix(s.Key, "/")
		if strings.HasPrefix(s.Key, "/") {
			return s, errors.New("a path is relative to its repository")
		}
		for seg := range strings.SplitSeq(s.Key, "/") {
			if s.Key != "" && (seg == "" || seg == "." || seg == "..") {
				return s, fmt.Errorf("path %q: empty, . and .. segments are not allowed", s.Key)
			}
		}
	case ScopeMergeRequest:
		s.Key = strings.TrimPrefix(s.Key, "!")
		if s.Key != "" && strings.Trim(s.Key, "0123456789") != "" {
			return s, errors.New("a merge_request key is the merge request's number")
		}
	case ScopeBranch:
		if strings.ContainsFunc(s.Key, unicode.IsSpace) {
			return s, errors.New("a branch name has no spaces")
		}
	case ScopeRepo:
		if s.Key != "" {
			return s, errors.New("a repo scope is the repository alone")
		}
		return s, nil
	}
	if s.Key == "" {
		return s, errors.New("key is empty")
	}
	return s, nil
}

// Same reports whether two scopes name one thing: repositories and ticket
// keys are matched without regard to case.
func (s Scope) Same(o Scope) bool {
	return s.Kind == o.Kind && strings.EqualFold(s.Repo, o.Repo) &&
		(s.Key == o.Key || s.Kind == ScopeTicket && strings.EqualFold(s.Key, o.Key))
}

// ParseScope reads a scope as an agent writes it: "kind:key", for a path,
// branch or merge_request optionally "kind:repo:key", with repo the
// default. A bare string is a path and "!N" a merge request; "mr" stands
// for merge_request. A whole repository is "repo:group/project", "repo:" for
// the default one, or its path "/" or ".": "path:group/project:/".
func ParseScope(text, repo string) (Scope, error) {
	text = strings.TrimSpace(text)
	s := Scope{Kind: ScopePath, Key: text}
	switch kind, rest, found := strings.Cut(text, ":"); {
	case strings.HasPrefix(text, "!"):
		s.Kind = ScopeMergeRequest
	case found && kind == "mr":
		s.Kind, s.Key = ScopeMergeRequest, rest
	case found && slices.Contains(ScopeKinds, ScopeKind(kind)):
		s.Kind, s.Key = ScopeKind(kind), rest
	case found:
		return s, fmt.Errorf("scope %q: unknown kind %q; write kind:key with path, ticket, branch, merge_request, alert, incident or repo "+
			"(a file with a colon in its name as path:<repo>:<file>)", text, kind)
	case text == "":
		return s, errors.New("scope is empty")
	}
	if s.Kind.InRepo() {
		r, key, named := strings.Cut(s.Key, ":")
		switch {
		case named:
			s.Repo, s.Key = r, key
		case s.Kind == ScopeRepo:
			s.Repo, s.Key = cmp.Or(s.Key, repo), ""
		default:
			s.Repo = repo
		}
		// a bare "/" or "." stays an error: it may mean a directory at hand
		if s.Kind == ScopePath && strings.HasPrefix(text, "path:") && (s.Key == "/" || s.Key == ".") {
			s.Kind, s.Key = ScopeRepo, ""
		}
		if s.Repo == "" {
			if s.Kind == ScopeRepo {
				return s, fmt.Errorf("scope %q: say the repository, as repo:group/project", text)
			}
			return s, fmt.Errorf("scope %q: say the repository, as %s:group/project:%s", text, s.Kind, s.Key)
		}
	}
	out, err := s.Normalize()
	if err != nil {
		return s, fmt.Errorf("scope %q: %w", text, err)
	}
	return out, nil
}

// Ref writes the scope as ParseScope reads it for a session of repo, which
// is also how people read it: a path of the repository is bare, its merge
// request "!N".
func (s Scope) Ref(repo string) string {
	switch {
	case s.Kind == ScopeRepo:
		return string(s.Kind) + ":" + s.Repo
	case s.Kind.InRepo() && (!strings.EqualFold(s.Repo, repo) || strings.Contains(s.Key, ":")):
		return string(s.Kind) + ":" + s.Repo + ":" + s.Key
	case s.Kind == ScopePath && !strings.HasPrefix(s.Key, "!"):
		return s.Key
	case s.Kind == ScopeMergeRequest:
		return "!" + s.Key
	}
	return string(s.Kind) + ":" + s.Key
}

func printable(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}

// ResponsibilityKind is a session's relationship to a scope.
type ResponsibilityKind string

// Responsibility kinds.
const (
	// Claims: others should ask before they change it.
	Claims    ResponsibilityKind = "claims"
	WorkingOn ResponsibilityKind = "working_on"
	Reviewing ResponsibilityKind = "reviewing"
	WaitingOn ResponsibilityKind = "waiting_on"
)

// Origin says how a responsibility came to be.
type Origin string

// Origins.
const (
	// OriginDerived: the helper observed it (touch with record).
	OriginDerived Origin = "derived"
	// OriginDeclared: the agent said so.
	OriginDeclared Origin = "declared"
)

// ScopeActivity says how recently a responsibility's session was at it.
type ScopeActivity string

// Activities; a responsibility with neither is older than an hour.
const (
	ActiveNow    ScopeActivity = "now"
	ActiveRecent ScopeActivity = "recent"
)

// Term says how long a responsibility lasts. At most one field is set;
// none means while the session runs. The server cuts every term to its
// configured maximum.
type Term struct {
	Until            *time.Time `json:"until,omitempty"`
	DurationSeconds  int64      `json:"duration_seconds,omitempty"`
	WhileSession     bool       `json:"while_session,omitempty"`
	UntilSubjectEnds bool       `json:"until_subject_ends,omitempty"`
}

// Responsibility is a session's relationship to a scope.
type Responsibility struct {
	ID     string             `json:"id"`
	Scope  Scope              `json:"scope"`
	Kind   ResponsibilityKind `json:"kind"`
	Origin Origin             `json:"origin"`
	Holder Principal          `json:"holder"`
	// ExpiresAt is when it ends at the latest; WhileSession and
	// UntilSubjectEnds say what ends it earlier.
	ExpiresAt        time.Time     `json:"expires_at"`
	WhileSession     bool          `json:"while_session,omitempty"`
	UntilSubjectEnds bool          `json:"until_subject_ends,omitempty"`
	Activity         ScopeActivity `json:"activity,omitempty"`
	// Stopped is set when the session ended.
	Stopped bool `json:"stopped,omitempty"`
	// AwaySince is set while the session is away: not heard from since then.
	AwaySince *time.Time `json:"away_since,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	// New is set in a touch answer the first time the session is told of
	// this claim.
	New bool `json:"new,omitempty"`
}

// DeclareRequest declares or changes responsibilities of one kind
// (POST /api/v1/sessions/{id}/responsibilities).
type DeclareRequest struct {
	Kind   ResponsibilityKind `json:"kind"`
	Scopes []Scope            `json:"scopes"`
	Term
}

// DeclareResponse holds what was declared and what other sessions hold on
// the same scopes, ranked. Overlaps never block.
type DeclareResponse struct {
	Responsibilities []Responsibility `json:"responsibilities"`
	Overlaps         []Responsibility `json:"overlaps,omitempty"`
}

// ScopeLookup is the answer of GET /api/v1/responsibilities, ranked: claims,
// oldest first, then sessions at it now, then in the last hour, then the
// rest.
type ScopeLookup struct {
	// Scope is the scope as the server spells it; older servers leave it out.
	Scope *Scope `json:"scope,omitempty"`
	// Unverified is set when a provider could not say whether the scope
	// exists.
	Unverified       bool             `json:"unverified,omitempty"`
	Responsibilities []Responsibility `json:"responsibilities"`
	// More is set when there are more than MaxScopeClaims.
	More bool `json:"more,omitempty"`
	// History is set when the request asks for it (history=1).
	History *ScopeHistory `json:"history,omitempty"`
}

// ListedResponsibility is a responsibility in an overview.
type ListedResponsibility struct {
	Responsibility
	// State is the holder's state, empty when the caller may not read the
	// session.
	State SessionState `json:"state,omitempty"`
}

// ScopeHistory is what a scope keeps: the messages about it and about what
// it covers or is covered by, and who held it before. It is absent for a
// scope whose kind has none and for a caller who may not read its
// repository or ticket.
type ScopeHistory struct {
	// Messages are a page of those in rooms the caller may read, newest
	// first, their bodies cut; NextBefore is the before of the next page.
	Messages   []ScopeNotice `json:"messages"`
	NextBefore int64         `json:"next_before,omitempty"`
	// HeldBefore are the sessions that held the scope and no longer do, the
	// latest first, at most MaxScopeClaims.
	HeldBefore     []PastHolder `json:"held_before,omitempty"`
	MoreHeldBefore bool         `json:"more_held_before,omitempty"`
}

// PastHolder is a session that held a scope, with the last it gave up.
type PastHolder struct {
	Holder Principal          `json:"holder"`
	Kind   ResponsibilityKind `json:"kind"`
	Scope  Scope              `json:"scope"`
	Until  time.Time          `json:"until"`
	// SessionReadable is set when the caller may read the session.
	SessionReadable bool `json:"session_readable,omitempty"`
}

// ResponsibilityOverview is the answer of
// GET /api/v1/responsibilities/overview.
type ResponsibilityOverview struct {
	// Responsibilities are those of the scope asked for, ranked as in
	// ScopeLookup, or else a page of all, by scope.
	Responsibilities []ListedResponsibility `json:"responsibilities"`
	// More is set when a scope has more than MaxScopeClaims.
	More bool `json:"more,omitempty"`
	// NextOffset is the offset of the next page, 0 on the last.
	NextOffset int `json:"next_offset,omitempty"`
	// Pins are the live pinned messages about the scopes, newest first;
	// MorePins is set when there are older ones.
	Pins     []ScopeNotice `json:"pins,omitempty"`
	MorePins bool          `json:"more_pins,omitempty"`
	// History is that of the scope asked for, without the messages in Pins.
	History *ScopeHistory `json:"history,omitempty"`
	// Repos and Holders are those of all responsibilities the caller may
	// see, to filter the list by.
	Repos   []string    `json:"repos,omitempty"`
	Holders []Principal `json:"holders,omitempty"`
}

// TouchRequest reports what a session is about to change or changed
// (POST /api/v1/sessions/{id}/touch).
type TouchRequest struct {
	Scopes []Scope `json:"scopes"`
	// Record records the scopes as derived working_on responsibilities.
	// Private sessions keep none.
	Record bool `json:"record,omitempty"`
}

// TouchResponse is what the session needs to know about the touched scopes.
type TouchResponse struct {
	// Notices are pinned notes and unexpired scoped warnings the session
	// was not told of yet, newest first; each comes once.
	Notices []ScopeNotice `json:"notices,omitempty"`
	// Claims are other sessions' claims on the scopes, oldest first.
	Claims []Responsibility `json:"claims,omitempty"`
	// Refused are the scopes the server did not take.
	Refused []RefusedScope `json:"refused,omitempty"`
	// More is set when further notices wait for the next touch.
	More bool `json:"more,omitempty"`
}

// ScopeNotice is a pinned message with its room. Its body is cut to
// RecentWarningBody bytes and marked truncated.
type ScopeNotice struct {
	Message
	Room RoomLink `json:"room"`
}

// RefusedScope is a scope the server did not take, and why.
type RefusedScope struct {
	Scope  Scope  `json:"scope"`
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

// PostMessageResponse is the answer of POST /api/v1/messages.
type PostMessageResponse struct {
	Message
	// Reach is set for a message with a scope, and for a question to a
	// stopped session.
	Reach *ScopeReach `json:"reach,omitempty"`
}

// ScopeReach says whom the scope of a posted message reached.
type ScopeReach struct {
	// Sessions were reached because of the scope, not counting mentions.
	Sessions []ReachedSession `json:"sessions,omitempty"`
	// Stopped are claimants, and the sessions a question names, that were
	// not reached: their sessions stopped.
	Stopped []ReachedSession `json:"stopped,omitempty"`
	// NobodyResponsible is set for a question or warning when both lists
	// are empty.
	NobodyResponsible bool `json:"nobody_responsible,omitempty"`
	// Waiting is set for a question that reached no running session: it
	// waits for the next session that comes to hold the scope, as long as
	// the asking session runs.
	Waiting bool `json:"waiting,omitempty"`
	// Pinned is set for a note or warning pinned to its scope.
	Pinned bool `json:"pinned,omitempty"`
}

// ReachedSession is a session a scope reached, or names.
type ReachedSession struct {
	Principal
	Kind    ResponsibilityKind `json:"kind"`
	Urgency Urgency            `json:"urgency,omitempty"`
	// AwaySince is set for a session that is away; it gets the message once
	// it is heard from again.
	AwaySince *time.Time `json:"away_since,omitempty"`
	// StoppedSince is set for a stopped session.
	StoppedSince *time.Time `json:"stopped_since,omitempty"`
}
