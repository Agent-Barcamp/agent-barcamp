package textsearch

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Agent-Barcamp/agent-barcamp/internal/transcript"
)

// Sizes of chunks, in bytes of indexed text.
const (
	// chunkTarget closes a chunk once it is reached; chunkMax is never
	// exceeded, so larger parts are split into windows of at most that.
	chunkTarget = 4 << 10
	chunkMax    = 8 << 10
	// outputHead and outputTail are the bytes of a tool output that are
	// indexed: its start, and its end, where errors and summaries go.
	outputHead = 16 << 10
	outputTail = 8 << 10
	// callMax caps the indexed arguments of a tool call, such as the
	// content of a written file.
	callMax = 8 << 10
	// turnMax caps the indexed text of a turn.
	turnMax = 512 << 10
)

// Chunk is one search unit of a turn: consecutive parts, or a window of a
// large part, of up to chunkMax bytes. Its text is split into the fields
// search weighs differently.
type Chunk struct {
	// Part is the index (in transcript.Parts) of the part the chunk starts
	// in, Byte where in that part's text.
	Part, Byte int
	// Prose holds prompts, assistant text and thinking; Calls tool calls
	// with their tool's name; Output tool outputs, each line once.
	Prose, Calls, Output string
	// Tools names the tools the chunk calls, in order.
	Tools []string
	// Body is the chunk as shown: each part with its kind.
	Body string
}

// Anchor names where the chunk starts in its turn: the part, and the byte
// within it unless that is 0, as in "7" or "7@8192".
func (c Chunk) Anchor() string {
	if c.Byte == 0 {
		return strconv.Itoa(c.Part)
	}
	return fmt.Sprintf("%d@%d", c.Part, c.Byte)
}

// window is an indexed piece of a part.
type window struct {
	part, from int
	text       string
	// skipped counts the bytes of the part left out before this window.
	skipped int
}

// windows splits the indexed text of part n into pieces of at most
// chunkMax bytes, at line ends where possible: a tool output keeps its
// head and tail, a tool call its start.
func windows(n int, p transcript.Part) []window {
	type piece struct {
		from    int
		text    string
		skipped int
	}
	text := p.Text
	pieces := []piece{{0, text, 0}}
	switch {
	case p.Kind == transcript.ToolOutput && len(text) > outputHead+outputTail:
		head := transcript.RuneStart(text, outputHead)
		tail := transcript.RuneStart(text, len(text)-outputTail)
		pieces = []piece{{0, text[:head], 0}, {tail, text[tail:], tail - head}}
	case p.Kind == transcript.ToolCall && len(text) > callMax:
		pieces = []piece{{0, text[:transcript.RuneStart(text, callMax)], 0}}
	}
	var out []window
	for _, pc := range pieces {
		skipped := pc.skipped
		for at := 0; at < len(pc.text); {
			end := len(pc.text)
			if end-at > chunkMax {
				end = transcript.RuneStart(pc.text, at+chunkMax)
				if nl := strings.LastIndexByte(pc.text[at:end], '\n'); nl > 0 {
					end = at + nl + 1
				}
			}
			out = append(out, window{part: n, from: pc.from + at, text: pc.text[at:end], skipped: skipped})
			skipped = 0
			at = end
		}
	}
	return out
}

// prefixes label the parts in a chunk's body.
var prefixes = map[transcript.Kind]string{
	transcript.Prompt:     "user: ",
	transcript.Text:       "assistant: ",
	transcript.Thinking:   "thinking: ",
	transcript.System:     "system: ",
	transcript.ToolOutput: "tool output: ",
}

// chunkBuilder collects windows into a chunk.
type chunkBuilder struct {
	c                    Chunk
	size                 int
	prose, calls, output []string
	body                 []string
	// lines holds the tool output lines indexed so far: a repeated line,
	// common in logs, is indexed once, so that it cannot outweigh prose.
	lines map[string]bool
}

// uniqueLines returns the lines of text that the chunk has not indexed.
func (b *chunkBuilder) uniqueLines(text string) string {
	if b.lines == nil {
		b.lines = map[string]bool{}
	}
	var out []string
	for line := range strings.SplitSeq(text, "\n") {
		if key := strings.TrimSpace(line); key != "" && !b.lines[key] {
			b.lines[key] = true
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

func (b *chunkBuilder) add(w window, p transcript.Part) {
	if b.size == 0 {
		b.c.Part, b.c.Byte = w.part, w.from
	}
	b.size += len(w.text)
	text := strings.TrimSuffix(w.text, "\n")
	switch p.Kind {
	case transcript.ToolCall:
		b.calls = append(b.calls, p.Tool+" "+text)
		if w.from == 0 {
			b.c.Tools = append(b.c.Tools, p.Tool)
		}
	case transcript.ToolOutput:
		b.output = append(b.output, b.uniqueLines(text))
	default:
		b.prose = append(b.prose, text)
	}
	if w.skipped > 0 {
		b.body = append(b.body, fmt.Sprintf("[%d bytes not indexed]", w.skipped))
	}
	switch {
	case w.from > 0:
		b.body = append(b.body, "… "+text)
	case p.Kind == transcript.ToolCall:
		b.body = append(b.body, "tool call "+p.Tool+": "+text)
	default:
		b.body = append(b.body, prefixes[p.Kind]+text)
	}
}

func (b *chunkBuilder) flush(out []Chunk) []Chunk {
	if b.size == 0 {
		return out
	}
	b.c.Prose = strings.Join(b.prose, "\n")
	b.c.Calls = strings.Join(b.calls, "\n")
	b.c.Output = strings.Join(b.output, "\n")
	b.c.Body = strings.Join(b.body, "\n")
	out = append(out, b.c)
	*b = chunkBuilder{}
	return out
}

// Chunks splits a turn's parts into chunks: consecutive parts up to
// chunkTarget bytes, and large parts in windows of at most chunkMax. Of a
// tool output only its head and tail are indexed, of a tool call its
// start, and of the turn at most turnMax bytes.
func Chunks(parts []transcript.Part) []Chunk {
	var (
		out   []Chunk
		b     chunkBuilder
		total int
	)
	for n, p := range parts {
		for _, w := range windows(n, p) {
			if total+len(w.text) > turnMax {
				return b.flush(out)
			}
			total += len(w.text)
			if b.size > 0 && b.size+len(w.text) > chunkMax {
				out = b.flush(out)
			}
			b.add(w, p)
			if b.size >= chunkTarget {
				out = b.flush(out)
			}
		}
	}
	return b.flush(out)
}

// Header is the context indexed with every chunk of a turn: the session's
// context (its repository and attribute values), the first line of the
// turn's prompt and the tools the chunk calls.
func Header(context []string, prompt string, tools []string) string {
	var fields []string
	if s := strings.Join(strings.Fields(strings.Join(context, " ")), " "); s != "" {
		fields = append(fields, s)
	}
	if line := transcript.FirstLine(prompt, 200); line != "" {
		fields = append(fields, line)
	}
	if len(tools) > 0 {
		fields = append(fields, strings.Join(tools, " "))
	}
	return strings.Join(fields, " | ")
}
