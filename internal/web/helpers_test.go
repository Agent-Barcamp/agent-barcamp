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

// One person's routine notes fold into their newest; warnings and
// questions go first and never fold.
func TestFold(t *testing.T) {
	bob := api.Principal{Person: "bob"}
	items := []api.ActivityItem{
		{Type: api.ActivityMessage, Kind: api.KindNote, Author: bob, Excerpt: "n1"},
		{Type: api.ActivitySessionEnded, Author: bob},
		{Type: api.ActivityMessage, Kind: api.KindNote, Author: bob, Excerpt: "n2"},
		{Type: api.ActivityMessage, Kind: api.KindWarning, Author: bob, Excerpt: "w"},
		{Type: api.ActivityMessage, Kind: api.KindQuestion, Author: bob, Excerpt: "q1"},
		{Type: api.ActivityMessage, Kind: api.KindQuestion, Author: bob, Excerpt: "q2"},
		{Type: api.ActivitySessionEnded, Author: bob},
	}
	got := fold(items, 4)
	var b strings.Builder
	for _, f := range got {
		fmt.Fprintf(&b, "%s%s+%d ", f.Kind, f.Excerpt, f.More)
	}
	if b.String() != "warningw+0 questionq1+0 questionq2+0 noten1+1 " {
		t.Fatalf("folded %s", b.String())
	}
}

func TestLocate(t *testing.T) {
	turn := api.Turn{Entries: []api.TranscriptEntry{{Key: "a", Content: "first\nexport X=sk-123 now"}}}
	if got := locate(turn, finding{EntryKey: "a", Line: 2, Start: 9, End: 15}); got != "sk-123" {
		t.Errorf("located %q", got)
	}
	for _, f := range []finding{{EntryKey: "b", Line: 1, End: 1}, {EntryKey: "a", Line: 3, End: 1}, {EntryKey: "a", Line: 1, Start: 2, End: 99}} {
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

func TestExcerpt(t *testing.T) {
	if got := excerpt("one two three", 2); got != "one two…" {
		t.Errorf("excerpt %q", got)
	}
	if got := excerpt(" one  two ", 2); got != "one two" {
		t.Errorf("excerpt %q", got)
	}
}
