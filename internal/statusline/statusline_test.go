package statusline

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
				Reason string      `json:"reason"`
				At     int64       `json:"at"`
				Status *api.Status `json:"status"`
			} `json:"snapshot"`
			Line        string `json:"line"`
			MemoryColor string `json:"memory_color"`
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
			segs := Segments(Snapshot{Reason: c.Snapshot.Reason, At: time.UnixMilli(c.Snapshot.At), Status: c.Snapshot.Status}, time.UnixMilli(c.Now), loc)
			if got := Plain(segs); got != c.Line {
				t.Errorf("line = %q, want %q", got, c.Line)
			}
			if got := MemoryColor(segs); string(got) != c.MemoryColor {
				t.Errorf("memory colour = %q, want %q", got, c.MemoryColor)
			}
		})
	}
}

func TestANSI(t *testing.T) {
	got := ANSI([]Segment{{Text: "a"}, {Text: "b", Color: Green}, {Text: "c", Dim: true}})
	if got != "a\x1b[32mb\x1b[0m\x1b[2mc\x1b[0m" {
		t.Fatalf("ANSI = %q", got)
	}
	if !strings.Contains(ANSI(Segments(Snapshot{Reason: ReasonAbsent}, time.Now(), nil)), "helper not running") {
		t.Fatal("absent line")
	}
}
