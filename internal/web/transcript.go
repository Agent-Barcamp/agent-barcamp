package web

import (
	"fmt"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/transcript"
)

// Limits of the session page.
const (
	// turnsPerPage is how many turns one session page renders.
	turnsPerPage = 25
	// outputPreview is how many bytes of a tool output show before
	// "Show all".
	outputPreview = 2 << 10
)

// turnView is one turn of the session page: its outline in the header and
// its parts in blocks.
type turnView struct {
	api.Turn
	Outline transcript.Outline
	Blocks  []block
	// Open renders the turn expanded; Target marks the turn a link named;
	// Day starts a new day (UTC) on the page.
	Open, Target, Day bool
	// Marks are where the server's scan found what holds the turn.
	Marks []secretMark
}

// block is one part of a turn, or a run of consecutive entries of one
// subagent, which renders as a single collapsed group.
type block struct {
	Part transcript.Part
	// Subagent, Entries, FirstLine and Parts describe a subagent run.
	Subagent  string
	Entries   int
	FirstLine string
	Parts     []transcript.Part
}

// blocks groups a turn's entries into blocks.
func blocks(entries []api.TranscriptEntry) []block {
	var out []block
	for i := 0; i < len(entries); {
		sub, _ := entries[i].SplitSubagent()
		j := i + 1
		for j < len(entries) {
			if s, _ := entries[j].SplitSubagent(); s != sub {
				break
			}
			j++
		}
		parts := transcript.Parts(entries[i:j])
		if sub == "" {
			for _, p := range parts {
				out = append(out, block{Part: p})
			}
		} else {
			b := block{Subagent: sub, Entries: j - i, Parts: parts}
			if len(parts) > 0 {
				b.FirstLine = transcript.FirstLine(parts[0].Text, 120)
			}
			out = append(out, b)
		}
		i = j
	}
	return out
}

// turnPage selects the page of turns to render: the page of the target
// turn, else the given page, else the last; the target, else the latest
// turn, opens.
type turnPage struct {
	Page, Pages int
	Turns       []turnView
}

func pageOf(turns []api.Turn, target int64, page int) turnPage {
	p := turnPage{Pages: max(1, (len(turns)+turnsPerPage-1)/turnsPerPage)}
	open := target
	if target != 0 {
		for i, t := range turns {
			if t.TurnSeq == target {
				page = i/turnsPerPage + 1
			}
		}
	}
	if page < 1 || page > p.Pages {
		page = p.Pages
	}
	if open == 0 && len(turns) > 0 {
		open = turns[len(turns)-1].TurnSeq
	}
	p.Page = page
	lastDay := ""
	for _, t := range turns[(page-1)*turnsPerPage : min(len(turns), page*turnsPerPage)] {
		o := transcript.OutlineOf(t)
		day := utcDay(o.Start)
		p.Turns = append(p.Turns, turnView{Turn: t, Outline: o, Blocks: blocks(t.Entries),
			Open: t.TurnSeq == open, Target: t.TurnSeq == target, Day: day != lastDay})
		lastDay = day
	}
	return p
}

// plural writes a count with its noun, leaving out zero counts.
func plural(n int, noun string) string {
	switch n {
	case 0:
		return ""
	case 1:
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// counts writes an outline's counts, such as "3 tool calls · 1 file".
func counts(o transcript.Outline) string {
	var out []string
	for _, c := range []string{plural(o.ToolCalls, "tool call"), plural(o.EditedFiles, "file"),
		plural(o.MessagesPosted, "message"), plural(o.Subagents, "subagent")} {
		if c != "" {
			out = append(out, c)
		}
	}
	return strings.Join(out, " · ")
}

// duration writes how long a turn ran as people say it: "45 s", "4 min",
// "1 h 5 min"; nothing under a second.
func duration(d time.Duration) string {
	switch {
	case d < time.Second:
		return ""
	case d < time.Minute:
		return fmt.Sprintf("%d s", int(d.Round(time.Second).Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Round(time.Minute).Minutes()))
	}
	d = d.Round(time.Minute)
	h, m := int(d.Hours()), int(d.Minutes())%60
	if m == 0 {
		return fmt.Sprintf("%d h", h)
	}
	return fmt.Sprintf("%d h %d min", h, m)
}

// preview is the start of a tool output, ending at a line break when
// there is one; rest the remainder.
func preview(s string) string {
	head, cut := transcript.Cut(s, outputPreview)
	if i := strings.LastIndexByte(head, '\n'); cut > 0 && i > 0 {
		head = head[:i+1]
	}
	return head
}

func rest(s string) string {
	return s[len(preview(s)):]
}

// lines counts the lines of a text.
func lines(s string) int {
	return strings.Count(strings.TrimRight(s, "\n"), "\n") + 1
}

// utcDay names the UTC day of t, which starts a day heading; the page's
// script regroups the headings by the reader's day.
func utcDay(t time.Time) string { return t.UTC().Format("2006-01-02") }
