package api

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// AttributeVisibility says who sees an attribute's value.
type AttributeVisibility string

// Attribute visibilities.
const (
	// VisibleToReaders shows the value to everyone who may read the session.
	VisibleToReaders AttributeVisibility = "readers"
	// VisibleToOwner shows the value only to the session's owner.
	VisibleToOwner AttributeVisibility = "owner"
)

// Limits of a session's attributes. The helper caps each value further by
// the attribute's configured maximum length.
const (
	MaxAttributes     = 32
	MaxAttributeValue = 500 // characters
	MaxAttributeLabel = 60  // characters
)

// Attribute is one configured fact about a session, such as its branch or
// ticket. Which attributes a session has, and where their values come from,
// is configuration (see docs/session-attributes.md); only the repository is
// a fixed field, because access control depends on it.
type Attribute struct {
	Name  string `json:"name"`
	Label string `json:"label,omitempty"`
	Value string `json:"value"`
	// Visibility is VisibleToReaders when empty.
	Visibility AttributeVisibility `json:"visibility,omitempty"`
	// Transcript marks a value derived from the session's transcript; a
	// private session never keeps one.
	Transcript bool `json:"transcript,omitempty"`
}

var attributeName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)

func validAttributeName(name string) error {
	if !attributeName.MatchString(name) {
		return fmt.Errorf("attribute name %q: use 1 to 40 lower-case letters, digits and _, starting with a letter", name)
	}
	return nil
}

func validVisibility(v AttributeVisibility) error {
	switch v {
	case "", VisibleToReaders, VisibleToOwner:
		return nil
	}
	return fmt.Errorf("attribute visibility %q: use readers or owner", v)
}

// Cap cuts s to at most n characters.
func Cap(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// MaxWorkingOn caps what a session works on, its subtitle, in characters.
const MaxWorkingOn = 40

// CleanWorkingOn makes what an agent says its session works on one
// printable line: control and format characters become spaces, and ""
// clears it. It cuts nothing; longer than MaxWorkingOn is refused.
func CleanWorkingOn(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)
	return OneLine(s)
}

// ShortenWorkingOn cuts a name nobody wrote for this, or that is already
// stored, to MaxWorkingOn characters at a word boundary; a single longer
// word is cut hard.
func ShortenWorkingOn(s string) string {
	r := []rune(s)
	if len(r) <= MaxWorkingOn {
		return s
	}
	cut := string(r[:MaxWorkingOn])
	if i := strings.LastIndexByte(cut, ' '); i > 0 && r[MaxWorkingOn] != ' ' {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ")
}

// Subtitle makes a session's name fit beside its handle and ticket: helpers
// before the ticket had its own field put it in front of up to 80
// characters.
func Subtitle(name, ticket string) string {
	if ticket != "" {
		name = strings.TrimPrefix(name, ticket+" · ")
	}
	return ShortenWorkingOn(name)
}

// OneLine trims s and joins its lines with single spaces.
func OneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// NormalizeAttributes checks names and visibilities, makes every value and
// label one trimmed line within the limits, sets the default visibility
// and drops attributes without a value. The result is never nil.
func NormalizeAttributes(attrs []Attribute) ([]Attribute, error) {
	if len(attrs) > MaxAttributes {
		return nil, fmt.Errorf("at most %d attributes", MaxAttributes)
	}
	out := make([]Attribute, 0, len(attrs))
	seen := map[string]bool{}
	for _, a := range attrs {
		if err := validAttributeName(a.Name); err != nil {
			return nil, err
		}
		if seen[a.Name] {
			return nil, fmt.Errorf("attribute %q appears twice", a.Name)
		}
		seen[a.Name] = true
		if err := validVisibility(a.Visibility); err != nil {
			return nil, err
		}
		if a.Visibility == "" {
			a.Visibility = VisibleToReaders
		}
		a.Value = Cap(OneLine(a.Value), MaxAttributeValue)
		a.Label = Cap(OneLine(a.Label), MaxAttributeLabel)
		if a.Value != "" {
			out = append(out, a)
		}
	}
	return out, nil
}

func filterAttributes(attrs []Attribute, keep func(Attribute) bool) []Attribute {
	out := make([]Attribute, 0, len(attrs))
	for _, a := range attrs {
		if keep(a) {
			out = append(out, a)
		}
	}
	return out
}

// ReaderAttributes returns the attributes everyone who may read the
// session sees.
func ReaderAttributes(attrs []Attribute) []Attribute {
	return filterAttributes(attrs, func(a Attribute) bool { return a.Visibility != VisibleToOwner })
}

// WithoutTranscript drops the attributes derived from the transcript.
func WithoutTranscript(attrs []Attribute) []Attribute {
	return filterAttributes(attrs, func(a Attribute) bool { return !a.Transcript })
}

// AttributeValue returns the value of the named attribute, or "".
func AttributeValue(attrs []Attribute, name string) string {
	for _, a := range attrs {
		if a.Name == name {
			return a.Value
		}
	}
	return ""
}

// MaxTicket caps the ticket key shown beside a session, in characters.
const MaxTicket = 40

// Ticket returns a session's ticket key, its ticket attribute, as one line
// of at most MaxTicket characters; "" without one. Pass only the attributes
// the reader may see: it is shown beside the session's handle.
func Ticket(attrs []Attribute) string {
	return Cap(OneLine(AttributeValue(attrs, "ticket")), MaxTicket)
}

// SessionName names a session for people: what it is working on (the
// working_on attribute, as Subtitle), else its branch, else the start of
// its id. It is "" without a session.
func SessionName(attrs []Attribute, id string) string {
	if v := AttributeValue(attrs, "working_on"); v != "" {
		return Subtitle(v, Ticket(attrs))
	}
	if v := AttributeValue(attrs, "branch"); v != "" {
		return v
	}
	return Cap(id, 8)
}

// AttributeFilter selects sessions whose attribute Name has Value.
type AttributeFilter struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// ParseAttributeFilter parses "name=value".
func ParseAttributeFilter(s string) (AttributeFilter, error) {
	name, value, ok := strings.Cut(s, "=")
	if !ok || value == "" {
		return AttributeFilter{}, fmt.Errorf("attribute filter %q: use name=value", s)
	}
	if err := validAttributeName(name); err != nil {
		return AttributeFilter{}, fmt.Errorf("attribute filter %q: use name=value; %w", s, err)
	}
	return AttributeFilter{Name: name, Value: value}, nil
}

// ParseAttributeFilters parses every "name=value" of a query parameter.
func ParseAttributeFilters(values []string) ([]AttributeFilter, error) {
	var out []AttributeFilter
	for _, v := range values {
		f, err := ParseAttributeFilter(v)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}

// MatchesAttributes reports whether attrs satisfy every filter.
func MatchesAttributes(attrs []Attribute, filters []AttributeFilter) bool {
	for _, f := range filters {
		if AttributeValue(attrs, f.Name) != f.Value {
			return false
		}
	}
	return true
}

// SourceType names where an attribute's value comes from.
type SourceType string

// Built-in derivations. The server's session configuration may use only
// these; the workstation's own configuration may also use the local
// sources of the helper (environment variables, git configuration and
// commands).
const (
	// SourceGitBranch is the branch checked out in the session's directory.
	SourceGitBranch SourceType = "git_branch"
	// SourceBranchRegex is the first match of Pattern in the branch name, or
	// its first capture group when it has one.
	SourceBranchRegex SourceType = "branch_regex"
	// SourceWorkstation is the workstation's enrolled name, else its host
	// name.
	SourceWorkstation SourceType = "workstation"
	// SourceWorkingOn is the title the person gave the session, else what its
	// agent says it works on (barcamp_working_on), else the harness's generated
	// title, else the first line of the latest prompt, at most MaxWorkingOn
	// characters; transcript-derived.
	SourceWorkingOn SourceType = "working_on"
	// SourceRecentPaths lists the files edited in the last Turns turns;
	// transcript-derived.
	SourceRecentPaths SourceType = "recent_paths"
	// SourceChangeRequest is the open merge or pull request of the branch;
	// off unless the workstation configures a forge.
	SourceChangeRequest SourceType = "change_request"
)

// BuiltinSource reports whether t is a built-in derivation.
func BuiltinSource(t SourceType) bool {
	switch t {
	case SourceGitBranch, SourceBranchRegex, SourceWorkstation, SourceWorkingOn, SourceRecentPaths, SourceChangeRequest:
		return true
	}
	return false
}

// TranscriptSource reports whether values of t are derived from the
// session's transcript.
func TranscriptSource(t SourceType) bool {
	return t == SourceWorkingOn || t == SourceRecentPaths
}

// AttributeSource is a built-in derivation and its parameters.
type AttributeSource struct {
	Type SourceType `json:"type"`
	// Pattern is the regular expression of SourceBranchRegex.
	Pattern string `json:"pattern,omitempty"`
	// Turns is how many turns SourceRecentPaths looks back; default 3.
	Turns int `json:"turns,omitempty"`
}

// AttributeSpec declares one attribute.
type AttributeSpec struct {
	Name       string              `json:"name"`
	Label      string              `json:"label,omitempty"`
	Visibility AttributeVisibility `json:"visibility,omitempty"`
	// MaxLength caps the value in characters; default 200, at most
	// MaxAttributeValue.
	MaxLength int             `json:"max_length,omitempty"`
	Source    AttributeSource `json:"source"`
	// Disabled switches off an attribute of the same name that another
	// layer of configuration declares.
	Disabled bool `json:"disabled,omitempty"`
}

// Validate checks the declaration; source types other than built-in ones
// are refused, except where local allows them.
func (s AttributeSpec) validate(local func(SourceType) bool) error {
	if err := validAttributeName(s.Name); err != nil {
		return err
	}
	if s.Disabled {
		return nil
	}
	if err := validVisibility(s.Visibility); err != nil {
		return err
	}
	if utf8.RuneCountInString(s.Label) > MaxAttributeLabel {
		return fmt.Errorf("attribute %q: label longer than %d characters", s.Name, MaxAttributeLabel)
	}
	if s.MaxLength < 0 || s.MaxLength > MaxAttributeValue {
		return fmt.Errorf("attribute %q: max_length must be between 1 and %d", s.Name, MaxAttributeValue)
	}
	if !BuiltinSource(s.Source.Type) && (local == nil || !local(s.Source.Type)) {
		return fmt.Errorf("attribute %q: unknown or not allowed source %q", s.Name, s.Source.Type)
	}
	if s.Source.Type == SourceBranchRegex {
		if s.Source.Pattern == "" {
			return fmt.Errorf("attribute %q: branch_regex needs a pattern", s.Name)
		}
		if _, err := regexp.Compile(s.Source.Pattern); err != nil {
			return fmt.Errorf("attribute %q: %w", s.Name, err)
		}
	}
	return nil
}

// RoomRule joins a session to the room of Kind keyed by the value of its
// attribute Attribute, when it has one.
type RoomRule struct {
	Kind      RoomKind `json:"kind"`
	Attribute string   `json:"attribute"`
}

// RoomConfig says which rooms a session joins when it starts. Unset
// switches take the next layer's value, and true at the last.
type RoomConfig struct {
	// Repository joins the room of the session's repository.
	Repository *bool `json:"repository,omitempty"`
	// General joins the general room.
	General *bool `json:"general,omitempty"`
	// Rules join rooms keyed by attributes. A layer that sets rules, even
	// an empty list, replaces the rules of the layers below it.
	Rules []RoomRule `json:"rules,omitempty"`
}

func (c RoomConfig) validate() error {
	for _, r := range c.Rules {
		if r.Kind != RoomRepo && r.Kind != RoomTask {
			return fmt.Errorf("room rule: kind %q, use repo or task", r.Kind)
		}
		if err := validAttributeName(r.Attribute); err != nil {
			return fmt.Errorf("room rule: %w", err)
		}
	}
	return nil
}

// RoomRef names a room by kind and key; the key of the general room may be
// empty.
type RoomRef struct {
	Kind RoomKind `json:"kind"`
	Key  string   `json:"key"`
}

// SessionConfig is the organization's session configuration that the
// server publishes to helpers at GET /api/v1/session-config. It only
// declares attributes, switches built-in derivations and sets room rules:
// it can never make a helper run a command or read an environment
// variable or file. The workstation's own configuration takes precedence.
type SessionConfig struct {
	Attributes []AttributeSpec `json:"attributes,omitempty"`
	Rooms      RoomConfig      `json:"rooms"`
}

// Validate checks the configuration and refuses every source that is not
// a built-in derivation.
func (c SessionConfig) Validate() error {
	return ValidateSessionConfig(c.Attributes, c.Rooms, nil)
}

// ValidateSessionConfig checks attribute declarations and room rules;
// local reports the further source types a workstation's configuration
// may use.
func ValidateSessionConfig(attrs []AttributeSpec, rooms RoomConfig, local func(SourceType) bool) error {
	seen := map[string]bool{}
	var errs []error
	for _, a := range attrs {
		if err := a.validate(local); err != nil {
			errs = append(errs, err)
			continue
		}
		if seen[a.Name] {
			errs = append(errs, fmt.Errorf("attribute %q is declared twice", a.Name))
		}
		seen[a.Name] = true
	}
	if err := rooms.validate(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
