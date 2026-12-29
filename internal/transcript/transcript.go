// Package transcript reads stored transcript turns for people and agents:
// it splits a turn's entries into prompts, text, tool calls and tool
// outputs, outlines a turn in one line, and cuts text to a size.
//
// The captured entries join an assistant record's blocks with newlines and
// mark tool calls, tool outputs and thinking with line prefixes (see
// internal/capture); Parts undoes that.
package transcript

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// Kind is what a part of a turn is.
type Kind string

// The kinds of parts.
const (
	Prompt     Kind = "prompt"
	Text       Kind = "text"
	Thinking   Kind = "thinking"
	ToolCall   Kind = "tool_call"
	ToolOutput Kind = "tool_output"
	System     Kind = "system"
)

// Part is one prompt, text, thinking, tool call or tool output of a turn.
type Part struct {
	Kind Kind
	// Tool names the tool of a call.
	Tool string
	// Text is the content; for a call its arguments, for an error output
	// it starts with "error: ".
	Text string
	At   time.Time
	// Subagent names the subagent that wrote the part, empty for the
	// session's own parts.
	Subagent string
}

// Line prefixes of the captured entries.
const (
	callPrefix     = "Tool call "
	resultPrefix   = "Tool result: "
	errorPrefix    = "Tool error: "
	thinkingPrefix = "Thinking: "
	searchPrefix   = "Web search: "
)

// Parts splits entries into parts, in order.
func Parts(entries []api.TranscriptEntry) []Part {
	var out []Part
	for _, e := range entries {
		sub, content := e.SplitSubagent()
		switch e.Role {
		case "user":
			out = append(out, Part{Kind: Prompt, Text: content, At: e.At, Subagent: sub})
			continue
		case "system":
			out = append(out, Part{Kind: System, Text: content, At: e.At, Subagent: sub})
			continue
		case "":
			continue
		}
		var cur *Part
		for line := range strings.SplitSeq(content, "\n") {
			if p, ok := startOf(line, e.Role); ok {
				p.At, p.Subagent = e.At, sub
				out = append(out, p)
				cur = &out[len(out)-1]
				continue
			}
			if cur == nil {
				kind := Text
				if e.Role == "tool" {
					kind = ToolOutput
				}
				out = append(out, Part{Kind: kind, Text: line, At: e.At, Subagent: sub})
				cur = &out[len(out)-1]
				continue
			}
			cur.Text += "\n" + line
		}
	}
	return out
}

// Prose returns the entries without their tool calls and tool outputs: the
// prompts, assistant text and thinking, as Parts splits them. Entries that
// hold nothing else are left out.
func Prose(entries []api.TranscriptEntry) []api.TranscriptEntry {
	out := []api.TranscriptEntry{}
	for _, e := range entries {
		var texts []string
		for _, p := range Parts([]api.TranscriptEntry{e}) {
			switch p.Kind {
			case ToolCall, ToolOutput:
				continue
			case Thinking:
				p.Text = thinkingPrefix + p.Text
			}
			texts = append(texts, p.Text)
		}
		if len(texts) == 0 {
			continue
		}
		e.Subagent, _ = e.SplitSubagent()
		e.Content = strings.Join(texts, "\n")
		out = append(out, e)
	}
	return out
}

// startOf reports whether a line starts a new part, and that part.
func startOf(line, role string) (Part, bool) {
	switch {
	case strings.HasPrefix(line, resultPrefix):
		return Part{Kind: ToolOutput, Text: strings.TrimPrefix(line, resultPrefix)}, true
	case strings.HasPrefix(line, errorPrefix):
		return Part{Kind: ToolOutput, Text: "error: " + strings.TrimPrefix(line, errorPrefix)}, true
	case role == "tool":
		return Part{}, false
	case strings.HasPrefix(line, callPrefix):
		if tool, args, ok := strings.Cut(strings.TrimPrefix(line, callPrefix), ": "); ok && !strings.ContainsRune(tool, ' ') {
			return Part{Kind: ToolCall, Tool: tool, Text: args}, true
		}
	case strings.HasPrefix(line, searchPrefix):
		return Part{Kind: ToolCall, Tool: "web_search", Text: strings.TrimPrefix(line, searchPrefix)}, true
	case strings.HasPrefix(line, thinkingPrefix):
		return Part{Kind: Thinking, Text: strings.TrimPrefix(line, thinkingPrefix)}, true
	}
	return Part{}, false
}

// maxSummary is the longest call summary in runes.
const maxSummary = 100

// summaryKeys are the arguments that say most about a call, best first.
var summaryKeys = []string{"file_path", "notebook_path", "command", "cmd", "pattern", "query", "url", "path", "description"}

// Summary describes a tool call in one line: the tool and its most telling
// argument.
func (p Part) Summary() string {
	arg := p.Text
	var obj map[string]any
	if json.Unmarshal([]byte(p.Text), &obj) == nil {
		arg = ""
		for _, k := range summaryKeys {
			if s, ok := obj[k].(string); ok && s != "" {
				arg = s
				break
			}
		}
	}
	line := p.Tool
	if arg = strings.Join(strings.Fields(strings.ReplaceAll(arg, "\n", " ⏎ ")), " "); arg != "" {
		line += " " + arg
	}
	return Ellipsis(line, maxSummary)
}

// maxPromptLine is the longest prompt line of an outline in runes.
const maxPromptLine = 120

// Outline is a turn in one line: when it ran, the first line of its prompt
// and what it and its subagents did.
type Outline struct {
	Seq            int64         `json:"turn_seq"`
	Start          time.Time     `json:"start"`
	Duration       time.Duration `json:"-"`
	Prompt         string        `json:"prompt,omitempty"`
	ToolCalls      int           `json:"tool_calls"`
	EditedFiles    int           `json:"edited_files"`
	MessagesPosted int           `json:"messages_posted"`
	// Subagents counts the distinct subagents, SubagentEntries their
	// entries.
	Subagents       int `json:"subagents,omitempty"`
	SubagentEntries int `json:"subagent_entries,omitempty"`
	// Outcome is the start of the turn's last assistant text, what it
	// came to, at most maxOutcome characters on one line.
	Outcome string `json:"outcome,omitempty"`
}

// maxOutcome is the longest Outline.Outcome in characters.
const maxOutcome = 200

// Subagent is one subagent's share of a turn.
type Subagent struct {
	ID      string `json:"id"`
	Entries int    `json:"entries"`
	// FirstLine is the first line of its first entry, its prompt.
	FirstLine string `json:"first_line,omitempty"`
}

// SubagentsOf lists the subagents of a turn's entries in order of their
// first entry.
func SubagentsOf(entries []api.TranscriptEntry) []Subagent {
	var out []Subagent
	index := map[string]int{}
	for _, e := range entries {
		id, content := e.SplitSubagent()
		if id == "" {
			continue
		}
		i, ok := index[id]
		if !ok {
			i = len(out)
			index[id] = i
			out = append(out, Subagent{ID: id})
		}
		out[i].Entries++
		if out[i].FirstLine == "" {
			out[i].FirstLine = FirstLine(content, maxPromptLine)
		}
	}
	return out
}

// patchFile finds the files of an apply_patch call.
var patchFile = regexp.MustCompile(`\*\*\* (?:Update|Add|Delete) File: ([^\\\n"]+)`)

// editTools are the tools whose file_path or notebook_path argument is
// the file they change.
var editTools = map[string]bool{"Edit": true, "MultiEdit": true, "Write": true, "NotebookEdit": true}

// OutlineOf outlines a turn.
func OutlineOf(t api.Turn) Outline {
	o := Outline{Seq: t.TurnSeq}
	var last time.Time
	for _, e := range t.Entries {
		if e.At.IsZero() {
			continue
		}
		if o.Start.IsZero() || e.At.Before(o.Start) {
			o.Start = e.At
		}
		if e.At.After(last) {
			last = e.At
		}
	}
	if !o.Start.IsZero() {
		o.Duration = last.Sub(o.Start)
	}
	files := map[string]bool{}
	for _, p := range Parts(t.Entries) {
		switch {
		case p.Kind == Prompt && p.Subagent == "" && o.Prompt == "":
			o.Prompt = FirstLine(p.Text, maxPromptLine)
		case p.Kind == Text && p.Subagent == "":
			o.Outcome = Ellipsis(strings.Join(strings.Fields(p.Text), " "), maxOutcome)
		case p.Kind == ToolCall:
			o.ToolCalls++
			if strings.HasSuffix(p.Tool, "barcamp_post") {
				o.MessagesPosted++
			}
			for _, f := range editedFiles(p) {
				files[f] = true
			}
		}
	}
	o.EditedFiles = len(files)
	subs := SubagentsOf(t.Entries)
	o.Subagents = len(subs)
	for _, s := range subs {
		o.SubagentEntries += s.Entries
	}
	return o
}

func editedFiles(p Part) []string {
	if editTools[p.Tool] {
		var args struct {
			FilePath     string `json:"file_path"`
			NotebookPath string `json:"notebook_path"`
		}
		if json.Unmarshal([]byte(p.Text), &args) == nil {
			if f := args.FilePath + args.NotebookPath; f != "" {
				return []string{f}
			}
		}
		return nil
	}
	var out []string
	for _, m := range patchFile.FindAllStringSubmatch(p.Text, -1) {
		out = append(out, strings.TrimSpace(m[1]))
	}
	return out
}

// FirstLine returns the first non-empty line of s, at most max runes.
func FirstLine(s string, max int) string {
	for line := range strings.SplitSeq(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return Ellipsis(line, max)
		}
	}
	return ""
}

// Ellipsis shortens s to at most max runes, ending in … when shortened.
func Ellipsis(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max-1]) + "…"
}

// Cut shortens s to at most max bytes without splitting a character and
// returns how many bytes it cut.
func Cut(s string, max int) (string, int) {
	if len(s) <= max {
		return s, 0
	}
	n := RuneStart(s, max)
	return s[:n], len(s) - n
}

// RuneStart returns the byte offset of the character at or before byte i
// of s, or len(s) for i past the end.
func RuneStart(s string, i int) int {
	i = min(i, len(s))
	for i > 0 && i < len(s) && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}
