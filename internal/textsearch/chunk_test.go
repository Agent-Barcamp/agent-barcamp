package textsearch

import (
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/transcript"
)

func TestChunksGroupSmallParts(t *testing.T) {
	parts := []transcript.Part{
		{Kind: transcript.Prompt, Text: "fix the upload"},
		{Kind: transcript.Thinking, Text: "look at storage"},
		{Kind: transcript.ToolCall, Tool: "Read", Text: `{"file_path":"a.go"}`},
		{Kind: transcript.ToolOutput, Text: "package a"},
		{Kind: transcript.Text, Text: "Done."},
	}
	cs := Chunks(parts)
	if len(cs) != 1 {
		t.Fatalf("%d chunks", len(cs))
	}
	c := cs[0]
	if c.Part != 0 || c.Byte != 0 || c.Anchor() != "0" {
		t.Fatalf("chunk start %+v", c)
	}
	if c.Prose != "fix the upload\nlook at storage\nDone." || c.Calls != `Read {"file_path":"a.go"}` || c.Output != "package a" {
		t.Fatalf("fields %q %q %q", c.Prose, c.Calls, c.Output)
	}
	if strings.Join(c.Tools, ",") != "Read" {
		t.Fatalf("tools %v", c.Tools)
	}
	want := "user: fix the upload\nthinking: look at storage\ntool call Read: {\"file_path\":\"a.go\"}\ntool output: package a\nassistant: Done."
	if c.Body != want {
		t.Fatalf("body %q", c.Body)
	}
}

func TestChunksIndexRepeatedLinesOnce(t *testing.T) {
	cs := Chunks([]transcript.Part{{Kind: transcript.ToolOutput, Text: "retry\nretry\n  retry\nok\nretry"}})
	if len(cs) != 1 || cs[0].Output != "retry\nok" || cs[0].Body != "tool output: retry\nretry\n  retry\nok\nretry" {
		t.Fatalf("chunks %+v", cs)
	}
}

func TestChunksSplitLargeParts(t *testing.T) {
	line := strings.Repeat("x", 99) + "\n"
	big := strings.Repeat(line, 100) // 10 000 bytes
	parts := []transcript.Part{
		{Kind: transcript.Prompt, Text: strings.Repeat("p", 3000)},
		{Kind: transcript.Text, Text: strings.Repeat("t", 3000)},
		{Kind: transcript.ToolOutput, Text: big},
	}
	cs := Chunks(parts)
	// prompt and text fill the first chunk past the target; the output
	// is split at a line boundary into two windows
	if len(cs) != 3 {
		t.Fatalf("%d chunks: %+v", len(cs), anchors(cs))
	}
	if got := anchors(cs); got != "0 2 2@8100" {
		t.Fatalf("anchors %s", got)
	}
	for _, c := range cs {
		if len(c.Prose)+len(c.Calls)+len(c.Output) > chunkMax {
			t.Fatalf("chunk %s has %d bytes", c.Anchor(), len(c.Prose)+len(c.Calls)+len(c.Output))
		}
	}
	if !strings.HasPrefix(cs[2].Body, "… ") {
		t.Fatalf("continued body %q", cs[2].Body[:10])
	}
}

func TestChunksCapToolOutput(t *testing.T) {
	head := strings.Repeat("h", outputHead)
	middle := strings.Repeat("m", 50_000)
	tail := strings.Repeat("t", outputTail)
	cs := Chunks([]transcript.Part{{Kind: transcript.ToolOutput, Text: head + middle + tail}})
	var indexed strings.Builder
	for _, c := range cs {
		indexed.WriteString(c.Output)
	}
	if strings.Contains(indexed.String(), "m") || indexed.Len() != outputHead+outputTail {
		t.Fatalf("indexed %d bytes", indexed.Len())
	}
	last := cs[len(cs)-1]
	if last.Byte+len(last.Output) != len(head+middle+tail) {
		t.Fatalf("tail chunk at %d+%d", last.Byte, len(last.Output))
	}
	found := false
	for _, c := range cs {
		found = found || strings.Contains(c.Body, "[50000 bytes not indexed]")
	}
	if !found {
		t.Fatal("no gap marker")
	}
}

func TestChunksCapTurn(t *testing.T) {
	var parts []transcript.Part
	for range 200 {
		parts = append(parts, transcript.Part{Kind: transcript.Text, Text: strings.Repeat("w ", 2000)})
	}
	total := 0
	for _, c := range Chunks(parts) {
		total += len(c.Prose)
	}
	if total > turnMax {
		t.Fatalf("indexed %d bytes of a turn", total)
	}
}

func TestHeader(t *testing.T) {
	got := Header([]string{"acme/api", "PROJ-7", "feat/PROJ-7-x"}, "fix the upload\nsecond line", []string{"Read", "Edit"})
	if got != "acme/api PROJ-7 feat/PROJ-7-x | fix the upload | Read Edit" {
		t.Fatalf("header %q", got)
	}
	if got := Header(nil, "", nil); got != "" {
		t.Fatalf("empty header %q", got)
	}
}

func anchors(cs []Chunk) string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Anchor())
	}
	return strings.Join(out, " ")
}
