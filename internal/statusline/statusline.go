// Package statusline renders the Agent Barcamp status line, the same text
// the Claude Code mod draws (plugins/claude-code/hooks/format.ts), for the
// classic statusLine command and the Codex statusline provider. The cases in
// plugins/testdata/statusline.json pin all renderers to one output.
package statusline

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// Color names a segment colour; "" is the terminal's default.
type Color string

// Segment colours.
const (
	Green  Color = "green"
	Red    Color = "red"
	Yellow Color = "yellow"
	Gray   Color = "gray"
)

// Segment is one run of the line.
type Segment struct {
	Text  string
	Color Color
	Dim   bool
}

// Reasons a snapshot was taken with.
const (
	ReasonOK     = "ok"
	ReasonAbsent = "absent" // no helper on the socket
	ReasonError  = "error"  // the helper answered badly
)

// Snapshot is one read of the helper's status.
type Snapshot struct {
	Reason string
	// At is when the status was read; a pending turn counts down from it.
	At     time.Time
	Status *api.Status
}

func countdown(seconds float64) string {
	total := int(math.Max(0, math.Round(seconds)))
	return fmt.Sprintf("%d:%02d", total/60, total%60)
}

// Memory renders the memory part; elapsed counts a pending turn down.
func Memory(m api.MemoryStatus, elapsed time.Duration, loc *time.Location) Segment {
	switch m.State {
	case api.MemoryPending:
		return Segment{Text: fmt.Sprintf("↑ turn %s in %s", turnOrUnknown(m.PendingTurn), countdown(float64(m.UploadInSeconds)-elapsed.Seconds()))}
	case api.MemoryUploading:
		return Segment{Text: "↑ uploading"}
	case api.MemoryOK:
		if m.LastUpload != nil {
			return Segment{Text: "✓ " + m.LastUpload.In(loc).Format("15:04"), Color: Green}
		}
		return Segment{Text: "✓", Color: Green}
	case api.MemoryFailed:
		return Segment{Text: fmt.Sprintf("⚠ %d queued", m.Queued), Color: Red}
	case api.MemoryQuarantined:
		turn := "?"
		if len(m.QuarantinedTurns) > 0 {
			turn = fmt.Sprint(m.QuarantinedTurns[0])
		}
		return Segment{Text: "⚠ review turn " + turn, Color: Yellow}
	case api.MemoryPrivate:
		return Segment{Text: "○ private", Dim: true}
	}
	return Segment{Text: "off", Dim: true}
}

func turnOrUnknown(n int64) string {
	if n == 0 {
		return "?"
	}
	return fmt.Sprint(n)
}

// Segments renders the line at now; loc is the zone of the upload time.
func Segments(s Snapshot, now time.Time, loc *time.Location) []Segment {
	if loc == nil {
		loc = time.Local
	}
	head := Segment{Text: "barcamp "}
	if s.Reason == ReasonAbsent || s.Status == nil {
		why := "helper not answering"
		if s.Reason == ReasonAbsent {
			why = "helper not running"
		}
		return []Segment{head, {Text: "○", Color: Gray}, {Text: " " + why, Dim: true}}
	}
	st := s.Status
	switch st.Enrolment.State {
	case api.EnrolNone, api.EnrolFailed:
		return []Segment{head, {Text: "○", Color: Gray}, {Text: " not signed in", Dim: true}}
	case api.EnrolRunning:
		return []Segment{head, {Text: "○", Color: Gray}, {Text: " signing in", Dim: true}}
	}
	elapsed := max(now.Sub(s.At), 0)
	memory := []Segment{{Text: "   memory "}, Memory(st.Memory, elapsed, loc)}
	if !st.Connected {
		return append([]Segment{head, {Text: "○", Color: Red}, {Text: " disconnected", Color: Red}}, memory...)
	}
	var keys []string
	for _, kind := range []api.RoomKind{api.RoomRepo, api.RoomTask, api.RoomGeneral} {
		for _, r := range st.Rooms {
			if r.Kind == kind {
				keys = append(keys, r.Key)
			}
		}
	}
	rooms := "no rooms"
	if len(keys) > 0 {
		rooms = strings.Join(keys, " · ")
	}
	return append([]Segment{
		head,
		{Text: "●", Color: Green},
		{Text: " " + rooms},
		{Text: fmt.Sprintf("   %d online", st.Online)},
	}, memory...)
}

// Plain joins the segments' text.
func Plain(segments []Segment) string {
	var b strings.Builder
	for _, s := range segments {
		b.WriteString(s.Text)
	}
	return b.String()
}

var ansi = map[Color]string{Green: "32", Red: "31", Yellow: "33", Gray: "90"}

// ANSI joins the segments with terminal colours.
func ANSI(segments []Segment) string {
	var b strings.Builder
	for _, s := range segments {
		var codes []string
		if s.Dim {
			codes = append(codes, "2")
		}
		if c, ok := ansi[s.Color]; ok {
			codes = append(codes, c)
		}
		if len(codes) == 0 {
			b.WriteString(s.Text)
			continue
		}
		fmt.Fprintf(&b, "\x1b[%sm%s\x1b[0m", strings.Join(codes, ";"), s.Text)
	}
	return b.String()
}

// MemoryColor returns the colour of the memory segment, as the shared test
// cases name it.
func MemoryColor(segments []Segment) Color {
	if len(segments) == 0 {
		return ""
	}
	last := segments[len(segments)-1]
	if len(segments) >= 2 && segments[len(segments)-2].Text == "   memory " {
		return last.Color
	}
	return ""
}
