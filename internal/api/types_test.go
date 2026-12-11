package api

import (
	"testing"
	"time"
)

func TestSplitSubagent(t *testing.T) {
	for _, c := range []struct {
		e                 TranscriptEntry
		subagent, content string
	}{
		{TranscriptEntry{Content: "review", Subagent: "agent-x1"}, "agent-x1", "review"},
		{TranscriptEntry{Content: "[subagent agent-x1] review"}, "agent-x1", "review"},
		{TranscriptEntry{Content: "[subagent not an id] x"}, "", "[subagent not an id] x"},
		{TranscriptEntry{Content: "plain"}, "", "plain"},
	} {
		if s, content := c.e.SplitSubagent(); s != c.subagent || content != c.content {
			t.Errorf("%+v: %q %q", c.e, s, content)
		}
	}
	if got := (TranscriptEntry{Content: "review", Subagent: "agent-x1"}).SubagentText(); got != "[subagent agent-x1] review" {
		t.Errorf("SubagentText = %q", got)
	}
}

func TestTurnCovers(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	turn := Turn{Entries: []TranscriptEntry{{At: t0.Add(time.Minute)}, {}, {At: t0}}}
	for d, want := range map[time.Duration]bool{-time.Second: false, 0: true, 30 * time.Second: true, time.Minute: true, time.Minute + 1: false} {
		if got := turn.Covers(t0.Add(d)); got != want {
			t.Errorf("Covers(t0+%v) = %v", d, got)
		}
	}
	if (Turn{Entries: []TranscriptEntry{{}}}).Covers(time.Time{}) {
		t.Error("a turn without times covers the zero time")
	}
}

func TestChunkID(t *testing.T) {
	for _, c := range []struct {
		part, off int
		want      string
	}{{0, 0, "s1/3/0"}, {7, 8192, "s1/3/7@8192"}} {
		id := ChunkID("s1", 3, c.part, c.off)
		if id != c.want {
			t.Fatalf("ChunkID = %q, want %q", id, c.want)
		}
		r, err := ParseChunkID(id)
		if err != nil || r != (ChunkRef{SessionID: "s1", TurnSeq: 3, Part: c.part, Byte: c.off}) {
			t.Fatalf("ParseChunkID(%q) = %+v, %v", id, r, err)
		}
	}
	for _, bad := range []string{"", "s1", "s1/3", "s1/x/0", "s1/0/0", "/3/0", "s1/3/-1", "s1/3/0@x", "s1/3/0@-2"} {
		if _, err := ParseChunkID(bad); err == nil {
			t.Errorf("ParseChunkID(%q) accepted", bad)
		}
	}
}
