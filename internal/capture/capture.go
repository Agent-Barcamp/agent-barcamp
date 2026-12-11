// Package capture reads Claude Code and Codex transcripts and turns their
// records into plain-text entries for session memory. It follows records by
// their own key (Claude Code's uuid, Codex's ordinal), never by byte offset
// alone, so a transcript that the harness replaced or compressed is read
// again from its start without capturing anything twice.
package capture

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
)

// Entry is one transcript record, normalised to text.
type Entry struct {
	// Key is the harness's own key of the record.
	Key string
	At  time.Time
	// Role is user, assistant, tool or system; empty for a record that
	// carries nothing worth keeping (it is returned so that its key counts
	// as read).
	Role    string
	Content string
	// Start marks a prompt that begins a turn.
	Start bool
	// End marks the harness's own record that a turn finished.
	End bool
	// Subagent names the subagent whose transcript the record is from.
	Subagent string
	// Paths are the files the record's tool calls edit, as the tool named
	// them.
	Paths []string
	// Cwd is the working directory the harness recorded for the record,
	// if it records one.
	Cwd string
	// Touched are the files and directories the record's tool calls name:
	// those they read, edit or search, and the directories shell commands
	// run in. Relative paths are made absolute against Cwd when it is
	// known.
	Touched []string
}

// Options tune how records become text.
type Options struct {
	// MaxToolOutput bounds the text kept of one tool call's input or
	// output; default 16 KiB.
	MaxToolOutput int
}

func (o Options) limit() int {
	if o.MaxToolOutput <= 0 {
		return 16 << 10
	}
	return o.MaxToolOutput
}

// DefaultMaxToolOutput is the default of Options.MaxToolOutput.
const DefaultMaxToolOutput = 16 << 10

// FileCursor remembers where the last read of one file stopped. Offset is
// only a hint: a read continues there when the line at LastLine still has
// the key LastKey, and reads the file from its start otherwise.
type FileCursor struct {
	Offset   int64  `json:"offset"`
	LastLine int64  `json:"last_line"`
	LastKey  string `json:"last_key"`
	// Lines counts the lines before Offset.
	Lines int64 `json:"lines"`
}

// Cursor is what a reader keeps between reads of one session.
type Cursor struct {
	Files map[string]*FileCursor `json:"files,omitempty"`
	// Seen holds the Claude Code keys already read.
	Seen map[string]bool `json:"seen,omitempty"`
	// Ordinal is the highest Codex key already read.
	Ordinal int64 `json:"ordinal,omitempty"`
	// Cwd is the working directory of Codex's latest turn context.
	Cwd string `json:"cwd,omitempty"`
	// Title is the harness's latest generated title of the session and
	// CustomTitle the latest one the person chose, both unredacted.
	Title       string `json:"title,omitempty"`
	CustomTitle string `json:"custom_title,omitempty"`
}

// SessionTitle returns the session's title: the one the person chose, else
// the latest generated one.
func (c Cursor) SessionTitle() string {
	if c.CustomTitle != "" {
		return c.CustomTitle
	}
	return c.Title
}

// Clone returns a deep copy of the cursor.
func (c Cursor) Clone() Cursor {
	out := Cursor{Ordinal: c.Ordinal, Seen: maps.Clone(c.Seen), Title: c.Title, CustomTitle: c.CustomTitle, Cwd: c.Cwd}
	if c.Files != nil {
		out.Files = map[string]*FileCursor{}
		for k, v := range c.Files {
			fc := *v
			out.Files[k] = &fc
		}
	}
	return out
}

func (c *Cursor) file(path string) *FileCursor {
	if c.Files == nil {
		c.Files = map[string]*FileCursor{}
	}
	fc, ok := c.Files[path]
	if !ok {
		fc = &FileCursor{}
		c.Files[path] = fc
	}
	return fc
}

// truncate keeps the head of s up to limit bytes, cut at whitespace so a
// token is either kept whole or dropped whole, and says how much it cut.
func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	if i := strings.LastIndexAny(s[:limit], " \t\r\n"); i > limit/2 {
		cut = i
	}
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n[truncated: %d of %d bytes kept]", cut, len(s))
}

// line is one complete line of a transcript file.
type line struct {
	no    int64 // 1-based line number in the file
	start int64 // byte offset of the line, -1 when unknown (compressed)
	data  []byte
}

// scanFile calls emit for every complete line of path after the cursor.
// keyOf returns a line's key, "" for a line without one. A path ending in
// .zst is decompressed and always read from its start.
func scanFile(path string, fc *FileCursor, keyOf func(line) string, emit func(line)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if strings.HasSuffix(path, ".zst") {
		dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return err
		}
		defer dec.Close()
		r := bufio.NewReaderSize(dec, 256<<10)
		var no int64
		for {
			data, err := r.ReadBytes('\n')
			if len(data) > 0 && data[len(data)-1] == '\n' {
				no++
				emit(line{no: no, start: -1, data: data})
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	start, lines := int64(0), int64(0)
	if fc.LastKey != "" && fc.Offset <= info.Size() && fc.LastLine < fc.Offset {
		if _, err := f.Seek(fc.LastLine, io.SeekStart); err == nil {
			data, _ := bufio.NewReaderSize(f, 64<<10).ReadBytes('\n')
			if keyOf(line{no: 0, start: fc.LastLine, data: data}) == fc.LastKey {
				start, lines = fc.Offset, fc.Lines
			}
		}
	}
	if start == 0 {
		*fc = FileCursor{}
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return err
	}
	r := bufio.NewReaderSize(f, 256<<10)
	pos := start
	for {
		data, err := r.ReadBytes('\n')
		if len(data) > 0 && data[len(data)-1] == '\n' {
			lines++
			l := line{no: lines, start: pos, data: data}
			pos += int64(len(data))
			if k := keyOf(l); k != "" {
				fc.LastLine, fc.LastKey = l.start, k
			}
			fc.Offset, fc.Lines = pos, lines
			emit(l)
		}
		// a line without its newline is still being written; the next
		// read takes it
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func trimLine(b []byte) []byte { return bytes.TrimSpace(b) }

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// Segment is a run of entries that belong to one turn.
type Segment struct {
	// Entries holds the records with content; records without content only
	// mark where turns start and end.
	Entries []Entry
	// Continues is set when the segment does not begin with a prompt, so it
	// belongs to the turn that was open before these entries.
	Continues bool
	// Closed is set when the turn ended: the harness recorded its end or
	// the next prompt followed.
	Closed bool
	// Cwds are the working directories of the segment's records, each
	// once, the latest last, and Touched the paths they touched; records
	// without content count too.
	Cwds    []string
	Touched []string
}

// Segments splits entries into turns: a turn runs from a prompt to the
// harness's end record or the next prompt.
func Segments(entries []Entry) []Segment {
	var out []Segment
	var cur *Segment
	for _, e := range entries {
		if e.Start || cur == nil {
			if cur != nil {
				cur.Closed = true
			}
			out = append(out, Segment{Continues: !e.Start})
			cur = &out[len(out)-1]
		}
		if e.Content != "" {
			cur.Entries = append(cur.Entries, e)
		}
		if e.Cwd != "" {
			cur.Cwds = append(slices.DeleteFunc(cur.Cwds, func(d string) bool { return d == e.Cwd }), e.Cwd)
		}
		cur.Touched = append(cur.Touched, e.Touched...)
		if e.End {
			cur.Closed = true
			cur = nil
		}
	}
	// a segment of bookkeeping alone carries nothing
	keep := out[:0]
	for _, s := range out {
		if len(s.Entries) > 0 || (s.Closed && s.Continues) {
			keep = append(keep, s)
		}
	}
	return keep
}
