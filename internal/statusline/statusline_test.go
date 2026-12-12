package statusline

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// TestSharedCases runs the cases every renderer of the line must match.
func TestSharedCases(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "plugins", "testdata", "statusline.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Cases []struct {
			Name     string `json:"name"`
			TimeZone string `json:"time_zone"`
			Now      int64  `json:"now"`
			Snapshot struct {
				Reason string       `json:"reason"`
				At     int64        `json:"at"`
				Status *api.Status  `json:"status"`
				OptOut agent.OptOut `json:"opt_out"`
			} `json:"snapshot"`
			Line        string `json:"line"`
			HeadColor   string `json:"head_color"`
			MemoryColor string `json:"memory_color"`
			ForYouColor string `json:"for_you_color"`
			Columns     int    `json:"columns"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Cases) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range file.Cases {
		t.Run(c.Name, func(t *testing.T) {
			loc, err := time.LoadLocation(c.TimeZone)
			if err != nil {
				t.Fatal(err)
			}
			segs := Segments(Snapshot{Reason: c.Snapshot.Reason, At: time.UnixMilli(c.Snapshot.At), Status: c.Snapshot.Status, OptOut: c.Snapshot.OptOut}, time.UnixMilli(c.Now), Options{Location: loc, Columns: c.Columns})
			if got := Plain(segs); got != c.Line {
				t.Errorf("line = %q, want %q", got, c.Line)
			}
			if got := segs[0].Color; string(got) != c.HeadColor {
				t.Errorf("head colour = %q, want %q", got, c.HeadColor)
			}
			if got := MemoryColor(segs); string(got) != c.MemoryColor {
				t.Errorf("memory colour = %q, want %q", got, c.MemoryColor)
			}
			if got := forYouColor(segs); string(got) != c.ForYouColor {
				t.Errorf("for you colour = %q, want %q", got, c.ForYouColor)
			}
		})
	}
}

// forYouColor is the colour of the `? N for you` part, "" without one.
func forYouColor(segments []Segment) Color {
	for _, s := range segments {
		if strings.HasSuffix(s.Text, " for you") {
			return s.Color
		}
	}
	return ""
}

// The states take the terminal's own sixteen colours, which its theme
// keeps readable on light and dark backgrounds; fixed colours fell to
// about 2:1 on white. Only the ember is fixed, dark enough for 3:1 on both.
func TestANSI(t *testing.T) {
	segs := []Segment{{Text: "a"}, {Text: "b", Color: Brand, Bold: true}, {Text: "c", Color: Muted}, {Text: "d", Color: Question}}
	for _, c := range []struct {
		mode ColorMode
		want string
	}{
		{TrueColor, "a\x1b[1;38;2;208;107;40mb\x1b[0m\x1b[90mc\x1b[0m\x1b[34md\x1b[0m"},
		{Color256, "a\x1b[1;38;5;166mb\x1b[0m\x1b[90mc\x1b[0m\x1b[34md\x1b[0m"},
		{NoColor, "abcd"},
	} {
		if got := ANSI(segs, c.mode); got != c.want {
			t.Errorf("mode %d: ANSI = %q, want %q", c.mode, got, c.want)
		}
	}
}

func TestColorModeFrom(t *testing.T) {
	for _, c := range []struct {
		env  map[string]string
		want ColorMode
	}{
		{map[string]string{}, Color256},
		{map[string]string{"COLORTERM": "truecolor"}, TrueColor},
		{map[string]string{"COLORTERM": "24bit"}, TrueColor},
		{map[string]string{"COLORTERM": "yes"}, Color256},
		{map[string]string{"COLORTERM": "truecolor", "NO_COLOR": "1"}, NoColor},
	} {
		if got := ColorModeFrom(func(k string) string { return c.env[k] }); got != c.want {
			t.Errorf("%v: mode %d, want %d", c.env, got, c.want)
		}
	}
}

func TestEnrolCommandPerHarness(t *testing.T) {
	st := &api.Status{Enrolment: api.EnrolStatus{State: api.EnrolNone}}
	snap := Snapshot{Reason: ReasonOK, Status: st}
	codex := Plain(Segments(snap, time.Now(), Options{EnrolCommand: EnrolCommandFor(api.HarnessCodex)}))
	if codex != "△ barcamp  not signed in · agent-barcamp enrol" {
		t.Errorf("codex line = %q", codex)
	}
	if got := EnrolCommandFor(api.HarnessClaudeCode); got != "/barcamp enrol" {
		t.Errorf("claude code enrol = %q", got)
	}
}

// Each harness's line names its own commands: a Codex person switches
// Agent Barcamp back on in a terminal, not with a slash command.
func TestOptionsForEachHarness(t *testing.T) {
	off := Snapshot{Reason: ReasonOK, Status: &api.Status{Connected: true}, OptOut: agent.OptOut{Off: true}}
	if got := Plain(Segments(off, time.Now(), OptionsFor(api.HarnessCodex))); got != "△ barcamp off · agent-barcamp on" {
		t.Errorf("codex = %q", got)
	}
	if got := Plain(Segments(off, time.Now(), OptionsFor(api.HarnessClaudeCode))); got != "△ barcamp off · /barcamp on" {
		t.Errorf("claude code = %q", got)
	}
	if o := OptionsFor(api.HarnessCodex); o.EnrolCommand != "agent-barcamp enrol" {
		t.Errorf("codex enrol = %q", o.EnrolCommand)
	}
}
