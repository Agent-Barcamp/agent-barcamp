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

// shade is a role's terminal colour: 24-bit and its nearest entry of the
// xterm 256-colour palette.
type shade struct {
	r, g, b uint8
	xterm   int
}

var shades = map[Color]shade{
	Brand:     {0xE8, 0x83, 0x3A, 173},
	OK:        {0x4C, 0xC3, 0x8A, 72},
	Error:     {0xE5, 0x65, 0x5D, 167},
	Attention: {0xE0, 0xB3, 0x41, 179},
	Question:  {0x6C, 0x8F, 0xF0, 69},
	Muted:     {0x8A, 0x93, 0xA6, 103},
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
			if c, ok := shades[s.Color]; ok {
				if mode == TrueColor {
					codes = append(codes, fmt.Sprintf("38;2;%d;%d;%d", c.r, c.g, c.b))
				} else {
					codes = append(codes, fmt.Sprintf("38;5;%d", c.xterm))
				}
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
