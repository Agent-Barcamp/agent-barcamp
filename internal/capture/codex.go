package capture

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Codex writes one rollout per thread: JSONL lines of
// {timestamp, type, ordinal, payload}. ordinal numbers the lines; rollouts
// written before it existed are keyed by line number, which is the same as
// long as the file only grows. Codex compresses rollouts that stayed cold
// for 7 days into <rollout>.jsonl.zst.

type codexRecord struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Ordinal   *int64          `json:"ordinal"`
	Payload   json.RawMessage `json:"payload"`
}

type codexPayload struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Cwd       string          `json:"cwd"`
	Message   string          `json:"message"`
	Reason    string          `json:"reason"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Input     string          `json:"input"`
	Output    json.RawMessage `json:"output"`
	Images    []any           `json:"images"`
	Content   []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Summary []struct {
		Text string `json:"text"`
	} `json:"summary"`
	Action *struct {
		Query            string   `json:"query"`
		Command          []string `json:"command"`
		WorkingDirectory string   `json:"working_directory"`
	} `json:"action"`
}

func codexOrdinal(l line, r codexRecord) int64 {
	if r.Ordinal != nil {
		return *r.Ordinal
	}
	return l.no
}

func codexKey(l line) string {
	var r codexRecord
	if json.Unmarshal(trimLine(l.data), &r) != nil {
		return ""
	}
	if l.no == 0 && r.Ordinal == nil {
		// a line read on its own has no line number to key by
		return ""
	}
	return strconv.FormatInt(codexOrdinal(l, r), 10)
}

// codexOutput reads a tool output: a string, or an object with content.
func codexOutput(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &o) == nil && len(o.Content) > 0 {
		return textOf(o.Content)
	}
	return string(raw)
}

// codexEntry turns a record into an entry; cur holds the working directory
// of the latest turn context, which a turn_context record changes.
func codexEntry(r codexRecord, cur *Cursor, o Options) (e Entry) {
	e.At = parseTime(r.Timestamp)
	var p codexPayload
	_ = json.Unmarshal(r.Payload, &p)
	if r.Type == "turn_context" && p.Cwd != "" {
		cur.Cwd = p.Cwd
	}
	e.Cwd = cur.Cwd
	defer func() { e.Touched = resolve(e.Cwd, e.Touched) }()
	limit := o.limit()
	switch r.Type {
	case "event_msg":
		switch p.Type {
		case "user_message":
			e.Role, e.Content = "user", p.Message
			if len(p.Images) > 0 {
				e.Content += "\n[" + strconv.Itoa(len(p.Images)) + " image(s)]"
			}
			e.Start = !isPeer(p.Message)
		case "task_complete":
			e.End = true
		case "turn_aborted":
			e.End = true
			e.Role, e.Content = "system", "Turn aborted: "+p.Reason
		}
	case "response_item":
		switch p.Type {
		case "message":
			// the user's prompt comes from its event; user and developer
			// messages here are context Codex injects
			if p.Role != "assistant" {
				break
			}
			var parts []string
			for _, c := range p.Content {
				if c.Text != "" {
					parts = append(parts, c.Text)
				}
			}
			e.Role, e.Content = "assistant", strings.Join(parts, "\n")
		case "reasoning":
			var parts []string
			for _, s := range p.Summary {
				if s.Text != "" {
					parts = append(parts, s.Text)
				}
			}
			if len(parts) > 0 {
				e.Role, e.Content = "assistant", "Thinking: "+strings.Join(parts, "\n")
			}
		case "function_call":
			e.Role, e.Content = "assistant", "Tool call "+p.Name+": "+truncate(p.Arguments, limit)
			if p.Name == "apply_patch" {
				var args struct {
					Input string `json:"input"`
				}
				if json.Unmarshal([]byte(p.Arguments), &args) == nil {
					e.Paths = patchPaths(args.Input)
				}
			}
			e.Touched = append(slices.Clone(e.Paths), commandDirs(p.Arguments)...)
		case "custom_tool_call":
			e.Role, e.Content = "assistant", "Tool call "+p.Name+": "+truncate(p.Input, limit)
			if p.Name == "apply_patch" {
				e.Paths = patchPaths(p.Input)
			}
			e.Touched = append(slices.Clone(e.Paths), commandDirs(p.Input)...)
		case "local_shell_call":
			if p.Action != nil {
				e.Role, e.Content = "assistant", "Tool call shell: "+truncate(strings.Join(p.Action.Command, " "), limit)
				e.Touched = append([]string{p.Action.WorkingDirectory}, commandDirs(strings.Join(p.Action.Command, " "))...)
			}
		case "web_search_call":
			if p.Action != nil {
				e.Role, e.Content = "assistant", "Web search: "+p.Action.Query
			}
		case "function_call_output", "custom_tool_call_output", "local_shell_call_output":
			e.Role, e.Content = "tool", "Tool result: "+truncate(codexOutput(p.Output), limit)
		}
	case "compacted":
		e.Role, e.Content = "system", "Conversation compacted."
		if p.Message != "" {
			e.Content += "\n" + p.Message
		}
	}
	return e
}

// patchFile matches the file headers of Codex's apply_patch format.
var patchFile = regexp.MustCompile(`(?m)^\*\*\* (?:Add|Update|Delete) File: (.+?)\s*$`)

// patchPaths returns the files an apply_patch input changes.
func patchPaths(patch string) []string {
	var out []string
	for _, m := range patchFile.FindAllStringSubmatch(patch, -1) {
		out = append(out, m[1])
	}
	return out
}

// CodexFile returns the file that holds a rollout now: the rollout itself,
// or its compressed copy once Codex compressed it.
func CodexFile(path string) string {
	if _, err := os.Stat(path); err != nil && !strings.HasSuffix(path, ".zst") {
		if _, err := os.Stat(path + ".zst"); err == nil {
			return path + ".zst"
		}
	}
	return path
}

// ReadCodex returns the records of a Codex rollout after the cursor's
// ordinal and advances it.
func ReadCodex(path string, cur *Cursor, o Options) ([]Entry, error) {
	file := CodexFile(path)
	var out []Entry
	err := scanFile(file, cur.file(file), codexKey, func(l line) {
		var r codexRecord
		if json.Unmarshal(trimLine(l.data), &r) != nil {
			return
		}
		n := codexOrdinal(l, r)
		if n <= cur.Ordinal {
			return
		}
		cur.Ordinal = n
		e := codexEntry(r, cur, o)
		e.Key = strconv.FormatInt(n, 10)
		out = append(out, e)
	})
	return out, err
}
