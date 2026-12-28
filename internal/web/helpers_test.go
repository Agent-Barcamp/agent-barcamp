package web

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
)

// A snippet reads as plain text even when a match sits inside a link.
func TestMarksPlainText(t *testing.T) {
	var b strings.Builder
	for _, s := range marks("user: see the [migration notes](https://example.org/notes/**retry**-**budget**) for `client.Do`") {
		if s.Mark {
			fmt.Fprintf(&b, "<%s>", s.Text)
		} else {
			b.WriteString(s.Text)
		}
	}
	if got := b.String(); got != "see the migration notes for client.Do" {
		t.Fatalf("snippet %q", got)
	}
	if got := marks("x **retry** y"); len(got) != 3 || !got[1].Mark || got[1].Text != "retry" {
		t.Fatalf("marks %+v", got)
	}
}

func TestDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		500 * time.Millisecond: "", 45 * time.Second: "45 s", 4 * time.Minute: "4 min", 95 * time.Second: "2 min",
		time.Hour: "1 h", 65 * time.Minute: "1 h 5 min",
	} {
		if got := duration(d); got != want {
			t.Errorf("duration(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestCount(t *testing.T) {
	for _, c := range []struct {
		n    int64
		noun string
		want string
	}{{0, "summary", "no summaries"}, {1, "message", "1 message"}, {3, "transcript part", "3 transcript parts"}} {
		if got := count(c.n, c.noun); got != c.want {
			t.Errorf("count(%d, %s) = %q", c.n, c.noun, got)
		}
	}
}

func TestLocate(t *testing.T) {
	turn := api.Turn{Entries: []api.TranscriptEntry{{Key: "a", Content: "first\nexport X=sk-123 now"}}}
	if got := locate(turn, finding{EntryKey: "a", Line: 2, Start: 15, End: 21}); got != "sk-123" {
		t.Errorf("located %q", got)
	}
	for _, f := range []finding{{EntryKey: "b", End: 1}, {EntryKey: "a"}, {EntryKey: "a", Start: 2, End: 99}} {
		if got := locate(turn, f); got != "" {
			t.Errorf("%+v located %q", f, got)
		}
	}
}

// The divider goes before the oldest of the n newest messages by others.
func TestMarkFirstUnread(t *testing.T) {
	v := &viewer{ID: auth.Identity{Person: "alice"}}
	msgs := []messageView{}
	for _, p := range []string{"bob", "bob", "alice", "bob"} {
		msgs = append(msgs, messageView{Message: api.Message{Author: api.Principal{Person: p}}})
	}
	markFirstUnread(msgs, 2, v)
	if !msgs[1].FirstUnread || msgs[0].FirstUnread || msgs[3].FirstUnread {
		t.Fatalf("divider at %+v", msgs)
	}
}

func TestStamp(t *testing.T) {
	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	for at, want := range map[time.Time]string{
		now.Add(-time.Hour):      "08:00 UTC",
		now.Add(-10 * time.Hour): "27 Dec 23:00 UTC",
		now.AddDate(-1, 0, 0):    "28 Dec 2025 09:00 UTC",
	} {
		if got := stamp(now, at); got != want {
			t.Errorf("stamp(%v) = %q, want %q", at, got, want)
		}
	}
}

func TestExcerpt(t *testing.T) {
	if got := excerpt("one two three", 2); got != "one two…" {
		t.Errorf("excerpt %q", got)
	}
	if got := excerpt(" one  two ", 2); got != "one two" {
		t.Errorf("excerpt %q", got)
	}
}
