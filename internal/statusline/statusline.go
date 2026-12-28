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
	"unicode/utf8"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// Color names the role of a segment's colour; "" is the terminal's
// default. Brand is Agent Barcamp itself and never a state.
type Color string

// Segment colour roles.
const (
	Brand     Color = "brand"
	OK        Color = "ok"
	Error     Color = "error"
	Attention Color = "attention"
	Question  Color = "question"
	Muted     Color = "muted"
)

// Segment is one run of the line.
type Segment struct {
	Text  string
	Color Color
	Bold  bool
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
	// OptOut is what the person switched off, from the helper or, without
	// one, the workstation's settings.
	OptOut agent.OptOut
}

// Options adjust the line to where it is drawn.
type Options struct {
	// Location is the zone of the upload time; time.Local when nil.
	Location *time.Location
	// EnrolCommand is how the person signs the workstation in;
	// EnrolCommandFor gives it per harness.
	EnrolCommand string
	// OnCommand is how the person switches Agent Barcamp back on;
	// OnCommandFor gives it per harness.
	OnCommand string
	// Columns is the width the line has; room names shorten to fit it. 0
	// keeps them whole.
	Columns int
}

// The glyphs the line shares with the pane and the web UI.
const (
	fireLit = "▲" // connected to Agent Barcamp
	fireOut = "△" // not signed in, helper down or disconnected
	seat    = "●" // a session around the fire
	// maxSeats is the most sessions drawn as seats; more show the count alone.
	maxSeats = 5
)

// OnCommandFor is what a person of harness h types to switch Agent
// Barcamp back on.
func OnCommandFor(h api.Harness) string {
	if h == api.HarnessCodex {
		return "agent-barcamp on"
	}
	return "/barcamp on"
}

// OptionsFor are the options of harness h's line: its own commands.
func OptionsFor(h api.Harness) Options {
	return Options{EnrolCommand: EnrolCommandFor(h), OnCommand: OnCommandFor(h)}
}

// EnrolCommandFor is what a person of harness h types to sign in.
func EnrolCommandFor(h api.Harness) string {
	if h == api.HarnessCodex {
		return "agent-barcamp enrol"
	}
	return "/barcamp enrol"
}

func countdown(seconds float64) string {
	total := int(math.Max(0, math.Round(seconds)))
	return fmt.Sprintf("%d:%02d", total/60, total%60)
}

// Memory renders the memory part; elapsed counts a pending turn down;
// always says that memory is switched off for every session.
func Memory(m api.MemoryStatus, elapsed time.Duration, loc *time.Location, always bool) Segment {
	switch m.State {
	case api.MemoryPending:
		return Segment{Text: "↑ uploads in " + countdown(float64(m.UploadInSeconds)-elapsed.Seconds()), Color: Muted}
	case api.MemoryUploading:
		return Segment{Text: "↑ uploading", Color: Muted}
	case api.MemoryOK:
		if m.LastUpload != nil {
			return Segment{Text: "✓ " + m.LastUpload.In(loc).Format("15:04"), Color: OK}
		}
		// nothing uploaded yet: a tick would read as something was
		return Segment{Text: "on", Color: Muted}
	case api.MemoryFailed:
		return Segment{Text: fmt.Sprintf("⚠ %d queued", m.Queued), Color: Error}
	case api.MemoryQuarantined:
		turn := "?"
		if len(m.QuarantinedTurns) > 0 {
			turn = fmt.Sprint(m.QuarantinedTurns[0])
		}
		return Segment{Text: "⚠ review part " + turn, Color: Attention}
	case api.MemoryPrivate:
		if always {
			return Segment{Text: "off · always", Color: Muted}
		}
		return Segment{Text: "○ private", Color: Muted}
	}
	return Segment{Text: "off", Color: Muted}
}

// aroundTheFire says how many sessions share the rooms, this one included.
func aroundTheFire(online int) string {
	if online <= 1 {
		return "alone so far"
	}
	return fmt.Sprintf("%d around the fire", online)
}

// seats draws up to maxSeats sessions as seats, none beyond that or for
// a session alone.
func seats(online int) string {
	if online <= 1 || online > maxSeats {
		return ""
	}
	return strings.Repeat(seat, online)
}

// namedRooms are the rooms the line names: every joined room but direct
// ones, whose key names two principals and what waits in them shows as
// "for you".
func namedRooms(all []api.StatusRoom) []api.StatusRoom {
	rooms := make([]api.StatusRoom, 0, len(all))
	for _, r := range all {
		if r.Kind != api.RoomDirect {
			rooms = append(rooms, r)
		}
	}
	return rooms
}

// roomNames are the rooms as the line shows them: by their key, as the web
// names them, with overflow columns taken off for a line that would not
// fit. A repository's owner part goes from the left behind an ellipsis
// (acme/api, …e/api, …/api), room by room in order; never the repository's
// own name nor another kind of room.
func roomNames(rooms []api.StatusRoom, overflow int) []string {
	need := max(overflow, 0)
	names := make([]string, 0, len(rooms))
	for _, r := range rooms {
		name := r.Key
		if slash := strings.LastIndex(r.Key, "/"); need > 0 && r.Kind == api.RoomRepo && slash > 0 {
			owner := []rune(r.Key[:slash])
			if save := min(need, len(owner)-1); save > 0 {
				need -= save
				name = "…" + string(owner[save+1:]) + r.Key[slash:]
			}
		}
		names = append(names, name)
	}
	return names
}

// Segments renders the line at now.
func Segments(s Snapshot, now time.Time, o Options) []Segment {
	loc := o.Location
	if loc == nil {
		loc = time.Local
	}
	enrol := o.EnrolCommand
	if enrol == "" {
		enrol = EnrolCommandFor(api.HarnessClaudeCode)
	}
	out := func(why string, c Color) []Segment {
		return []Segment{{Text: fireOut + " barcamp", Color: c}, {Text: "  " + why, Color: c}}
	}
	if s.OptOut.Off {
		on := o.OnCommand
		if on == "" {
			on = OnCommandFor(api.HarnessClaudeCode)
		}
		return []Segment{{Text: fireOut + " barcamp off", Color: Muted}, {Text: " · " + on, Color: Muted}}
	}
	if s.Reason == ReasonAbsent || s.Status == nil {
		if s.Reason == ReasonAbsent {
			return out("helper not running · start a new session", Muted)
		}
		return out("helper not answering", Muted)
	}
	st := s.Status
	switch st.Enrolment.State {
	case api.EnrolNone, api.EnrolFailed:
		return out("not signed in · "+enrol, Muted)
	case api.EnrolRunning:
		return out("signing in", Muted)
	}
	elapsed := max(now.Sub(s.At), 0)
	memory := []Segment{{Text: "  memory ", Color: Muted}, Memory(st.Memory, elapsed, loc, s.OptOut.MemoryOff)}
	if !st.Connected {
		return append(out("disconnected, retrying", Error), memory...)
	}
	// the helper orders the rooms as configured
	rooms := namedRooms(st.Rooms)
	full := line(roomNames(rooms, 0), st, memory)
	if over := utf8.RuneCountInString(Plain(full)) - o.Columns; o.Columns > 0 && over > 0 {
		return line(roomNames(rooms, over), st, memory)
	}
	return full
}

// line is a connected line with the rooms named names.
func line(names []string, st *api.Status, memory []Segment) []Segment {
	line := []Segment{{Text: fireLit + " barcamp", Color: Brand, Bold: true}, {Text: " "}}
	if st.SessionHandle != "" {
		who := st.SessionHandle
		if st.SessionTicket != "" {
			who += " · " + st.SessionTicket
		}
		line = append(line, Segment{Text: " " + who + " "})
	}
	if len(names) == 0 {
		line = append(line, Segment{Text: " no rooms", Color: Muted})
	}
	for _, name := range names {
		line = append(line, Segment{Text: " "}, Segment{Text: "#", Color: Muted}, Segment{Text: name})
	}
	line = append(line, Segment{Text: "  "})
	// what waits for the person takes the place of who is around the fire:
	// questions apart from held turns
	held := min(max(st.HeldTurns, 0), st.ForYou)
	if st.SessionHandle != "" {
		// questions the person has to decide are not among the agent's waiting ones
		waiting := st.Waiting
		if n := st.Decisions; n > 0 {
			waits := "waits"
			if n > 1 {
				waits = "wait"
			}
			line = append(line, Segment{Text: fmt.Sprintf("⚑ %d %s for you", n, waits), Color: Attention}, Segment{Text: "  "})
			waiting = max(waiting-n, 0)
		}
		line = append(line, Segment{Text: fmt.Sprintf("⇄ %d talking", st.Talking)})
		if st.Decisions == 0 || waiting > 0 {
			line = append(line, Segment{Text: fmt.Sprintf(" · %d waiting", waiting)})
		}
		if held > 0 {
			line = append(line, Segment{Text: fmt.Sprintf("  ⚠ %d to review", held), Color: Attention})
		}
		return append(line, memory...)
	}
	if questions := st.ForYou - held; questions > 0 {
		line = append(line, Segment{Text: fmt.Sprintf("? %d for you", questions), Color: Question})
		if held > 0 {
			line = append(line, Segment{Text: "  "})
		}
	}
	if held > 0 {
		line = append(line, Segment{Text: fmt.Sprintf("⚠ %d to review", held), Color: Attention})
	}
	if st.ForYou > 0 {
		return append(line, memory...)
	}
	if drawn := seats(st.Online); drawn != "" {
		line = append(line, Segment{Text: drawn + " "})
	}
	line = append(line, Segment{Text: aroundTheFire(st.Online)})
	return append(line, memory...)
}

// Plain joins the segments' text.
func Plain(segments []Segment) string {
	var b strings.Builder
	for _, s := range segments {
		b.WriteString(s.Text)
	}
	return b.String()
}

// MemoryColor returns the colour of the memory segment, as the shared test
// cases name it.
func MemoryColor(segments []Segment) Color {
	if len(segments) < 2 || segments[len(segments)-2].Text != "  memory " {
		return ""
	}
	return segments[len(segments)-1].Color
}
