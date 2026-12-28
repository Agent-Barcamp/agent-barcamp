package api

import (
	"slices"
	"strings"
	"testing"
)

func TestSessionName(t *testing.T) {
	id := "0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0"
	for _, c := range []struct {
		attrs []Attribute
		want  string
	}{
		{[]Attribute{{Name: "branch", Value: "feat/limits"}, {Name: "working_on", Value: "Token bucket rate limiting"}}, "Token bucket rate limiting"},
		{[]Attribute{{Name: "branch", Value: "feat/limits"}}, "feat/limits"},
		{[]Attribute{{Name: "ticket", Value: "PROJ-1"}}, "0f1e2d3c"},
		{nil, "0f1e2d3c"},
	} {
		if got := SessionName(c.attrs, id); got != c.want {
			t.Errorf("SessionName(%v) = %q, want %q", c.attrs, got, c.want)
		}
	}
	if got := SessionName(nil, ""); got != "" {
		t.Errorf("no session: %q", got)
	}
}

func TestCleanWorkingOn(t *testing.T) {
	long := "Kafka client CA " + strings.Repeat("x", 90)
	for in, want := range map[string]string{
		"  Rotating the\nclient CA\u0007  ": "Rotating the client CA",
		"\u202eevil\u200b text\x1b[31m":     "evil text [31m",
		"":                                  "",
		" \n\t ":                            "",
		// cleaning never cuts: the caller refuses or shortens
		long: long,
	} {
		if got := CleanWorkingOn(in); got != want {
			t.Errorf("CleanWorkingOn(%q) = %q, want %q", in, got, want)
		}
	}
}

// A fallback name is cut at a word boundary, a single longer word hard.
func TestShortenWorkingOn(t *testing.T) {
	exact := strings.Repeat("ä", MaxWorkingOn)
	for in, want := range map[string]string{
		"":          "",
		exact:       exact,
		exact + "ä": exact,
		"checkout service fails to export OpenTelemetry traces": "checkout service fails to export",
		// the 40th character ends a word
		"checkout service fails to export traces of staging": "checkout service fails to export traces",
		"fix " + strings.Repeat("x", 50):                     "fix",
	} {
		if got := ShortenWorkingOn(in); got != want {
			t.Errorf("ShortenWorkingOn(%q) = %q, want %q", in, got, want)
		}
	}
}

// Older helpers stored up to 80 characters with the ticket in front; the
// ticket is its own field now.
func TestSubtitle(t *testing.T) {
	for _, c := range []struct{ name, ticket, want string }{
		{"PROJ-319 · checkout service fails to export OpenTelemetry traces in staging (read-", "PROJ-319", "checkout service fails to export"},
		{"PROJ-319: rotate the CA", "PROJ-319", "PROJ-319: rotate the CA"},
		{"PROJ-319 · rotate the CA", "", "PROJ-319 · rotate the CA"},
		{"rate limiter", "PROJ-319", "rate limiter"},
	} {
		if got := Subtitle(c.name, c.ticket); got != c.want {
			t.Errorf("Subtitle(%q, %q) = %q, want %q", c.name, c.ticket, got, c.want)
		}
	}
	attrs := []Attribute{{Name: "ticket", Value: "PROJ-1"}, {Name: "working_on", Value: "PROJ-1 · login"}}
	if got := SessionName(attrs, "abcdef012"); got != "login" {
		t.Errorf("SessionName = %q", got)
	}
}

func TestNormalizeAttributes(t *testing.T) {
	got, err := NormalizeAttributes([]Attribute{
		{Name: "branch", Label: " Branch ", Value: " main\n"},
		{Name: "empty", Value: "  "},
		{Name: "secret", Value: "x", Visibility: VisibleToOwner},
		{Name: "long", Value: strings.Repeat("ä", MaxAttributeValue+10), Label: strings.Repeat("l", MaxAttributeLabel+1)},
		{Name: "lines", Value: "one\ntwo\r\nthree"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []Attribute{
		{Name: "branch", Label: "Branch", Value: "main", Visibility: VisibleToReaders},
		{Name: "secret", Value: "x", Visibility: VisibleToOwner},
		{Name: "long", Label: strings.Repeat("l", MaxAttributeLabel), Value: strings.Repeat("ä", MaxAttributeValue), Visibility: VisibleToReaders},
		{Name: "lines", Value: "one two three", Visibility: VisibleToReaders},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if out, err := NormalizeAttributes(nil); err != nil || out == nil || len(out) != 0 {
		t.Fatalf("nil: %v %v", out, err)
	}

	for name, bad := range map[string][]Attribute{
		"bad name":       {{Name: "Branch", Value: "x"}},
		"empty name":     {{Name: "", Value: "x"}},
		"long name":      {{Name: strings.Repeat("a", 41), Value: "x"}},
		"duplicate":      {{Name: "a", Value: "x"}, {Name: "a", Value: "y"}},
		"bad visibility": {{Name: "a", Value: "x", Visibility: "everyone"}},
		"too many":       slices.Repeat([]Attribute{{Name: "a", Value: "x"}}, MaxAttributes+1),
	} {
		if _, err := NormalizeAttributes(bad); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestAttributeFilters(t *testing.T) {
	attrs := []Attribute{
		{Name: "ticket", Value: "PROJ-1", Visibility: VisibleToReaders},
		{Name: "email", Value: "a@example.org", Visibility: VisibleToOwner},
		{Name: "working_on", Value: "login", Visibility: VisibleToReaders, Transcript: true},
	}
	if got := ReaderAttributes(attrs); len(got) != 2 || got[0].Name != "ticket" || got[1].Name != "working_on" {
		t.Errorf("ReaderAttributes = %+v", got)
	}
	if got := WithoutTranscript(attrs); len(got) != 2 || got[1].Name != "email" {
		t.Errorf("WithoutTranscript = %+v", got)
	}
	if v := AttributeValue(attrs, "ticket"); v != "PROJ-1" {
		t.Errorf("AttributeValue = %q", v)
	}
	if v := AttributeValue(attrs, "none"); v != "" {
		t.Errorf("AttributeValue(none) = %q", v)
	}

	f, err := ParseAttributeFilter("ticket=PROJ-1=x")
	if err != nil || f != (AttributeFilter{Name: "ticket", Value: "PROJ-1=x"}) {
		t.Errorf("ParseAttributeFilter = %+v %v", f, err)
	}
	for _, bad := range []string{"ticket", "=x", "Ticket=x", "ticket="} {
		if _, err := ParseAttributeFilter(bad); err == nil {
			t.Errorf("ParseAttributeFilter(%q): no error", bad)
		}
	}
	if !MatchesAttributes(attrs, []AttributeFilter{{Name: "ticket", Value: "PROJ-1"}}) {
		t.Error("ticket filter does not match")
	}
	if MatchesAttributes(attrs, []AttributeFilter{{Name: "ticket", Value: "PROJ-1"}, {Name: "working_on", Value: "x"}}) {
		t.Error("a filter of two matches one")
	}
}

func TestSessionConfigValidate(t *testing.T) {
	ok := SessionConfig{
		Attributes: []AttributeSpec{
			{Name: "branch", Source: AttributeSource{Type: SourceGitBranch}},
			{Name: "ticket", Label: "Ticket", Source: AttributeSource{Type: SourceBranchRegex, Pattern: `([A-Z][A-Z0-9]+-\d+)`}},
			{Name: "workstation", Source: AttributeSource{Type: SourceWorkstation}, Visibility: VisibleToOwner},
			{Name: "working_on", Source: AttributeSource{Type: SourceWorkingOn}},
			{Name: "recent_paths", Source: AttributeSource{Type: SourceRecentPaths, Turns: 5}},
			{Name: "change_request", Source: AttributeSource{Type: SourceChangeRequest}},
			{Name: "off", Disabled: true},
		},
		Rooms: RoomConfig{Rules: []RoomRule{{Kind: RoomTask, Attribute: "ticket"}, {Kind: RoomRepo, Attribute: "branch"}}},
	}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]SessionConfig{
		// The server's configuration must never run anything on a workstation.
		"command":      {Attributes: []AttributeSpec{{Name: "x", Source: AttributeSource{Type: "command"}}}},
		"env":          {Attributes: []AttributeSpec{{Name: "x", Source: AttributeSource{Type: "env"}}}},
		"git config":   {Attributes: []AttributeSpec{{Name: "x", Source: AttributeSource{Type: "git_config"}}}},
		"unknown":      {Attributes: []AttributeSpec{{Name: "x", Source: AttributeSource{Type: "file"}}}},
		"bad regex":    {Attributes: []AttributeSpec{{Name: "x", Source: AttributeSource{Type: SourceBranchRegex, Pattern: "("}}}},
		"no pattern":   {Attributes: []AttributeSpec{{Name: "x", Source: AttributeSource{Type: SourceBranchRegex}}}},
		"bad name":     {Attributes: []AttributeSpec{{Name: "X", Source: AttributeSource{Type: SourceGitBranch}}}},
		"duplicate":    {Attributes: []AttributeSpec{{Name: "x", Source: AttributeSource{Type: SourceGitBranch}}, {Name: "x", Source: AttributeSource{Type: SourceGitBranch}}}},
		"visibility":   {Attributes: []AttributeSpec{{Name: "x", Source: AttributeSource{Type: SourceGitBranch}, Visibility: "all"}}},
		"max length":   {Attributes: []AttributeSpec{{Name: "x", Source: AttributeSource{Type: SourceGitBranch}, MaxLength: MaxAttributeValue + 1}}},
		"direct rule":  {Rooms: RoomConfig{Rules: []RoomRule{{Kind: RoomDirect, Attribute: "x"}}}},
		"general rule": {Rooms: RoomConfig{Rules: []RoomRule{{Kind: RoomGeneral, Attribute: "x"}}}},
		"rule no attr": {Rooms: RoomConfig{Rules: []RoomRule{{Kind: RoomTask}}}},
	} {
		if err := bad.Validate(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
