package capture

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Claude Code writes one JSONL file per session. Records with a uuid form a
// tree through parentUuid; rewinding and compaction append records instead
// of editing lines. Subagents write their own files in the same format
// under <session>/subagents/. Claude Code may set a whole file aside as
// <session>.jsonl.superseded-<time> or <session>.orphaned-<time>-<x>.jsonl
// and write a new one, so the reader keeps every uuid it has read and reads
// set-aside copies too.

type claudeRecord struct {
	Type             string          `json:"type"`
	Subtype          string          `json:"subtype"`
	UUID             string          `json:"uuid"`
	Timestamp        string          `json:"timestamp"`
	Cwd              string          `json:"cwd"`
	IsMeta           bool            `json:"isMeta"`
	IsCompactSummary bool            `json:"isCompactSummary"`
	Content          json.RawMessage `json:"content"`
	// AITitle, CustomTitle and Summary are the session titles of
	// "ai-title", "custom-title" and "summary" records, which carry no
	// uuid; see claudeTitle.
	AITitle     string `json:"aiTitle"`
	CustomTitle string `json:"customTitle"`
	Summary     string `json:"summary"`
	Message     *struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type claudeBlock struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	Thinking string          `json:"thinking"`
	Name     string          `json:"name"`
	Input    json.RawMessage `json:"input"`
	Content  json.RawMessage `json:"content"`
	IsError  bool            `json:"is_error"`
}

// peer messages delivered into a session are user records too, but they
// arrive inside a turn and do not start one
var peerMarkers = []string{"[barcamp:msg:", "[barcamp:retract:"}

func isPeer(s string) bool {
	for _, m := range peerMarkers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

func claudeKey(l line) string {
	var r struct {
		UUID string `json:"uuid"`
	}
	if json.Unmarshal(trimLine(l.data), &r) != nil {
		return ""
	}
	return r.UUID
}

// textOf flattens a tool result's content, a string or a list of blocks.
func textOf(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []claudeBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			parts = append(parts, b.Text)
		case "image":
			parts = append(parts, "[image]")
		default:
			parts = append(parts, "["+b.Type+"]")
		}
	}
	return strings.Join(parts, "\n")
}

// compactJSON renders a tool input on one line.
func compactJSON(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	data, _ := json.Marshal(v)
	return string(data)
}

func claudeEntry(r claudeRecord, o Options) Entry {
	e := Entry{Key: r.UUID, At: parseTime(r.Timestamp), Cwd: r.Cwd}
	limit := o.limit()
	switch r.Type {
	case "system":
		switch r.Subtype {
		case "turn_duration":
			e.End = true
		case "compact_boundary":
			e.Role, e.Content = "system", "Conversation compacted."
		case "local_command":
			e.Role, e.Content = "system", textOf(r.Content)
		}
		return e
	case "user", "assistant":
	default:
		return e
	}
	if r.Message == nil || r.IsMeta {
		return e
	}
	var s string
	if json.Unmarshal(r.Message.Content, &s) == nil {
		if r.Type == "user" && r.IsCompactSummary {
			e.Role, e.Content = "system", "Compaction summary:\n"+s
			return e
		}
		e.Role, e.Content = r.Type, s
		e.Start = r.Type == "user" && !isPeer(s)
		return e
	}
	var blocks []claudeBlock
	if json.Unmarshal(r.Message.Content, &blocks) != nil {
		return e
	}
	var parts []string
	text, tool := false, false
	for _, b := range blocks {
		switch b.Type {
		case "text":
			parts = append(parts, b.Text)
			text = true
		case "thinking":
			if b.Thinking != "" {
				parts = append(parts, "Thinking: "+b.Thinking)
			}
		case "tool_use":
			parts = append(parts, "Tool call "+b.Name+": "+truncate(compactJSON(b.Input), limit))
			if p := claudeEditedPath(b); p != "" {
				e.Paths = append(e.Paths, p)
			}
			e.Touched = append(e.Touched, resolve(r.Cwd, claudeTouched(b))...)
		case "tool_result":
			prefix := "Tool result: "
			if b.IsError {
				prefix = "Tool error: "
			}
			parts = append(parts, prefix+truncate(textOf(b.Content), limit))
			tool = true
		case "image":
			parts = append(parts, "[image]")
		}
	}
	if len(parts) == 0 {
		return e
	}
	e.Role, e.Content = r.Type, strings.Join(parts, "\n")
	if tool {
		e.Role = "tool"
	}
	e.Start = r.Type == "user" && text && !tool && !r.IsCompactSummary && !isPeer(e.Content)
	return e
}

// claudeEditedPath returns the file a tool call edits, or "".
func claudeEditedPath(b claudeBlock) string {
	switch b.Name {
	case "Edit", "MultiEdit", "Write", "NotebookEdit":
	default:
		return ""
	}
	var in struct {
		FilePath     string `json:"file_path"`
		NotebookPath string `json:"notebook_path"`
	}
	if json.Unmarshal(b.Input, &in) != nil {
		return ""
	}
	if in.FilePath != "" {
		return in.FilePath
	}
	return in.NotebookPath
}

// claudeTouched returns the files and directories a tool call names: a
// file it reads or writes, a directory it searches, or directories its
// shell command changes to.
func claudeTouched(b claudeBlock) []string {
	var in struct {
		FilePath     string `json:"file_path"`
		NotebookPath string `json:"notebook_path"`
		Path         string `json:"path"`
		Command      string `json:"command"`
	}
	if json.Unmarshal(b.Input, &in) != nil {
		return nil
	}
	out := []string{in.FilePath, in.NotebookPath, in.Path}
	if b.Name == "Bash" {
		out = append(out, commandDirs(in.Command)...)
	}
	return out
}

// setClaudeTitle records the session title a record sets. Current Claude
// Code writes its generated title as {"type": "ai-title", "aiTitle": ...};
// "custom-title" records hold a title the person chose with /rename, which
// wins over generated ones, and "summary" records are what older releases
// wrote instead of "ai-title". Neither of the last two shows up in recent
// transcripts, but both are cheap to keep for transcripts that have them.
func setClaudeTitle(cur *Cursor, r claudeRecord) {
	switch {
	case r.Type == "ai-title" && r.AITitle != "":
		cur.Title = r.AITitle
	case r.Type == "summary" && r.Summary != "":
		cur.Title = r.Summary
	case r.Type == "custom-title" && r.CustomTitle != "":
		cur.CustomTitle = r.CustomTitle
	}
}

// claudeFiles returns the set-aside copies of a transcript, oldest first,
// then the transcript itself.
func claudeFiles(path string) []string {
	base := strings.TrimSuffix(path, ".jsonl")
	var aside []string
	a, _ := filepath.Glob(path + ".superseded-*")
	b, _ := filepath.Glob(base + ".orphaned-*.jsonl")
	aside = append(append(aside, a...), b...)
	sort.Strings(aside)
	return append(aside, path)
}

// subagentFiles returns the session's subagent transcripts.
func subagentFiles(path string) []string {
	files, _ := filepath.Glob(filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents", "*.jsonl"))
	sort.Strings(files)
	return files
}

// ReadClaude returns the records of a Claude Code session that the cursor
// has not seen, in conversation order: the main transcript's records in
// file order, with the subagents' records placed by time among them. It
// records every returned key in the cursor.
func ReadClaude(path string, cur *Cursor, o Options) ([]Entry, error) {
	if cur.Seen == nil {
		cur.Seen = map[string]bool{}
	}
	read := func(file string, sub string) ([]Entry, error) {
		var out []Entry
		err := scanFile(file, cur.file(file), claudeKey, func(l line) {
			var r claudeRecord
			if json.Unmarshal(trimLine(l.data), &r) != nil {
				return
			}
			if sub == "" {
				setClaudeTitle(cur, r)
			}
			if r.UUID == "" || cur.Seen[r.UUID] {
				return
			}
			cur.Seen[r.UUID] = true
			e := claudeEntry(r, o)
			if sub != "" {
				e.Start, e.End, e.Subagent = false, false, sub
			}
			out = append(out, e)
		})
		return out, err
	}
	var main []Entry
	for _, f := range claudeFiles(path) {
		entries, err := read(f, "")
		if err != nil && !(os.IsNotExist(err) && f != path) {
			return main, err
		}
		main = append(main, entries...)
	}
	var subs []Entry
	for _, f := range subagentFiles(path) {
		entries, err := read(f, strings.TrimSuffix(filepath.Base(f), ".jsonl"))
		if err != nil {
			continue
		}
		subs = append(subs, entries...)
	}
	return mergeByTime(main, subs), nil
}

// mergeByTime places each of extra before the first entry of main that is
// later than it, keeping main's order.
func mergeByTime(main, extra []Entry) []Entry {
	if len(extra) == 0 {
		return main
	}
	sort.SliceStable(extra, func(i, j int) bool { return extra[i].At.Before(extra[j].At) })
	out := make([]Entry, 0, len(main)+len(extra))
	j := 0
	for _, e := range main {
		for j < len(extra) && !e.At.IsZero() && extra[j].At.Before(e.At) {
			out = append(out, extra[j])
			j++
		}
		out = append(out, e)
	}
	return append(out, extra[j:]...)
}
