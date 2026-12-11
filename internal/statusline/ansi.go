package statusline

import (
	"fmt"
	"strings"
)

// ColorMode is what colours a terminal draws.
type ColorMode int

// Colour modes, from none to 24-bit.
const (
	NoColor ColorMode = iota
	Color256
	TrueColor
)

// ColorModeFrom picks the mode from the environment: none when NO_COLOR
// is set (no-color.org), 24-bit when COLORTERM says the terminal draws it,
// else the 256-colour palette.
func ColorModeFrom(getenv func(string) string) ColorMode {
	if getenv("NO_COLOR") != "" {
		return NoColor
	}
	switch getenv("COLORTERM") {
	case "truecolor", "24bit":
		return TrueColor
	}
	return Color256
}

// EmberHex is the ember, the one fixed colour of every line, for renderers
// that take a colour by name: dark enough for 3:1 on white and on a dark
// background.
const EmberHex = "#d06b28"

// ember is EmberHex in 24 bits and as its nearest xterm 256-colour entry.
var ember = struct {
	r, g, b uint8
	xterm   int
}{0xD0, 0x6B, 0x28, 166}

// states are the terminal's own sixteen colours (SGR codes), so its theme
// keeps them readable on light and dark backgrounds alike.
var states = map[Color]string{
	OK:        "32",
	Error:     "31",
	Attention: "33",
	Question:  "34",
	Muted:     "90",
}

// ANSI joins the segments with terminal colours in mode.
func ANSI(segments []Segment, mode ColorMode) string {
	var b strings.Builder
	for _, s := range segments {
		var codes []string
		if mode != NoColor {
			if s.Bold {
				codes = append(codes, "1")
			}
			switch {
			case s.Color == Brand && mode == TrueColor:
				codes = append(codes, fmt.Sprintf("38;2;%d;%d;%d", ember.r, ember.g, ember.b))
			case s.Color == Brand:
				codes = append(codes, fmt.Sprintf("38;5;%d", ember.xterm))
			case states[s.Color] != "":
				codes = append(codes, states[s.Color])
			}
		}
		if len(codes) == 0 {
			b.WriteString(s.Text)
			continue
		}
		fmt.Fprintf(&b, "\x1b[%sm%s\x1b[0m", strings.Join(codes, ";"), s.Text)
	}
	return b.String()
}
