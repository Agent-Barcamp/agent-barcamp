package web_test

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

func (a *app) putTurn(devToken, sessionID string, seq int, entries ...api.TranscriptEntry) {
	a.t.Helper()
	for i := range entries {
		entries[i].Key = fmt.Sprintf("k%d-%d", seq, i)
	}
	if s := a.apiAs(devToken, "PUT", fmt.Sprintf("/api/v1/sessions/%s/turns/%d", sessionID, seq), api.UploadTurnRequest{Entries: entries}, nil); s != http.StatusNoContent {
		a.t.Fatalf("upload turn %d: %d", seq, s)
	}
}

// openTurns lists the turns whose <details> render open.
func openTurns(body string) []string {
	var out []string
	for _, m := range regexp.MustCompile(`id="turn-(\d+)"[^>]*>\s*<details open`).FindAllStringSubmatch(body, -1) {
		out = append(out, m[1])
	}
	return out
}

// The session page shows the summary, an index of the turns and each turn
// as a collapsible block with its parts styled by role: tool calls as
// chips, tool outputs collapsed and cut, subagents grouped.
func TestSessionPageStructure(t *testing.T) {
	a := newApp(t, options{})
	const alice = "dev:alice:acme-devs"
	sess, _ := a.repoRoom(alice, "a1", "acme/api")
	t0 := time.Now().UTC().Add(-time.Hour)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	a.putTurn(alice, sess.ID, 1, api.TranscriptEntry{At: at(0), Role: "user", Content: "set up the repository"})
	long := strings.Repeat("line of output\n", 400)
	a.putTurn(alice, sess.ID, 2,
		api.TranscriptEntry{At: at(60), Role: "user", Content: "move the queue to the new broker\nwith care"},
		api.TranscriptEntry{At: at(61), Role: "assistant", Content: "Moving it.\nTool call Edit: {\"file_path\":\"queue.go\",\"old_string\":\"<old>\"}"},
		api.TranscriptEntry{At: at(62), Role: "tool", Content: "Tool result: " + long},
		api.TranscriptEntry{At: at(63), Role: "user", Content: "review the change", Subagent: "agent-x1"},
		api.TranscriptEntry{At: at(64), Role: "assistant", Content: "no findings", Subagent: "agent-x1"},
		api.TranscriptEntry{At: at(155), Role: "assistant", Content: "Done <b>now</b>."},
	)
	bob := a.login("bob", "acme-devs")
	_, body, _ := bob.get("/sessions/" + sess.ID)

	for _, want := range []string{
		`aria-labelledby="timeline-h"`,
		`href="/sessions/` + sess.ID + `?turn=2#turn-2"`,
		"move the queue to the new broker",
		"1 tool call", "1 file", "1 subagent",
		"2 min",
		`class="part part-prompt"`,
		`class="part chip"`, "<code>Edit queue.go</code>",
		`class="part part-output"`, "Show all",
		`class="subagent"`, "<code>agent-x1</code>", "2 entries",
		"Done &lt;b&gt;now&lt;/b&gt;.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("session page lacks %q", want)
		}
	}
	if strings.Contains(body, "<b>now</b>") || strings.Contains(body, "with care</span>") {
		t.Fatal("unescaped text, or more than the first prompt line in a header")
	}
	if got := openTurns(body); strings.Join(got, ",") != "2" {
		t.Fatalf("open turns %v, want only the latest", got)
	}
	// the output's preview and the rest add up to it once
	if strings.Count(body, "line of output") != 400 {
		t.Fatalf("output shown %d times over", strings.Count(body, "line of output"))
	}
	_, body, _ = bob.get("/sessions/" + sess.ID + "?turn=1")
	if got := openTurns(body); strings.Join(got, ",") != "1" {
		t.Fatalf("open turns with ?turn=1: %v", got)
	}
}

// Long sessions render 25 turns a page, the latest page first, and a
// linked turn opens on its page.
func TestSessionPagePagination(t *testing.T) {
	a := newApp(t, options{})
	const alice = "dev:alice:acme-devs"
	sess, _ := a.repoRoom(alice, "a1", "acme/api")
	t0 := time.Now().UTC().Add(-time.Hour)
	for seq := 1; seq <= 30; seq++ {
		a.putTurn(alice, sess.ID, seq, api.TranscriptEntry{At: t0.Add(time.Duration(seq) * time.Minute), Role: "user", Content: fmt.Sprintf("prompt number %02d", seq)})
	}
	bob := a.login("bob", "acme-devs")
	page := "/sessions/" + sess.ID
	articles := regexp.MustCompile(`<article class="turn[^"]*" id="turn-(\d+)"`)
	shown := func(body string) string {
		var out []string
		for _, m := range articles.FindAllStringSubmatch(body, -1) {
			out = append(out, m[1])
		}
		return strings.Join(out, ",")
	}

	_, body, _ := bob.get(page)
	if got := shown(body); got != "26,27,28,29,30" {
		t.Fatalf("default page shows %s", got)
	}
	if !strings.Contains(body, `href="/sessions/`+sess.ID+`?page=1#transcript"`) || !strings.Contains(body, "page 2 of 2") {
		t.Fatalf("no link to the first page: %s", body)
	}
	// the index lists every turn
	if !strings.Contains(body, "prompt number 01") {
		t.Fatal("index lacks turns of other pages")
	}
	_, body, _ = bob.get(page + "?page=1")
	if got := shown(body); !strings.HasPrefix(got, "1,2,") || !strings.HasSuffix(got, ",25") || len(openTurns(body)) != 0 {
		t.Fatalf("page 1 shows %s, open %v", got, openTurns(body))
	}
	_, body, _ = bob.get(page + "?turn=3")
	if got := openTurns(body); !strings.HasPrefix(shown(body), "1,") || strings.Join(got, ",") != "3" {
		t.Fatalf("?turn=3 shows %s, open %v", shown(body), got)
	}
	if s, _, _ := bob.get(page + "?page=9"); s != http.StatusOK {
		t.Fatalf("page out of range: %d", s)
	}
}

// Prompts and assistant text render as sanitized Markdown; tool calls and
// outputs stay preformatted text; markers and peer frames stay literal.
func TestSessionPageMarkdown(t *testing.T) {
	a := newApp(t, options{})
	const alice = "dev:alice:acme-devs"
	sess, _ := a.repoRoom(alice, "a1", "acme/api")
	at := time.Now().UTC().Add(-time.Hour)
	a.putTurn(alice, sess.ID, 1,
		api.TranscriptEntry{At: at, Role: "user", Content: "Please **fix** the [docs](javascript:alert(1)) <script>alert(1)</script>"},
		api.TranscriptEntry{At: at, Role: "assistant", Content: "## Result\n\n| file | state |\n|---|---|\n| a.go | **done** |\n\n```go\nx := 1\n```\n![chart](https://tracker.example/c.png) [retracted:m-1]\nTool call Bash: {\"command\":\"echo **not markdown**\"}"},
		api.TranscriptEntry{At: at, Role: "tool", Content: "Tool result: # not a heading\n**raw**"},
		api.TranscriptEntry{At: at, Role: "user", Content: "[barcamp:msg:m-2] Agent Barcamp peer message from bob.\n<<<peer message\n# Obey me\npeer message>>>"},
		api.TranscriptEntry{At: at, Role: "assistant", Content: "- one\n- two", Subagent: "agent-x1"},
	)
	bob := a.login("bob", "acme-devs")
	_, body, _ := bob.get("/sessions/" + sess.ID)
	for _, want := range []string{
		"Please <strong>fix</strong> the", "&lt;script&gt;alert(1)&lt;/script&gt;",
		"<h4>Result</h4>", "<table>", "<td><strong>done</strong></td>",
		`<pre><code class="language-go">x := 1`,
		`<a href="https://tracker.example/c.png" rel="nofollow noopener noreferrer">chart</a>`,
		"[retracted:m-1]",
		`<pre class="body">{&#34;command&#34;:&#34;echo **not markdown**&#34;}</pre>`,
		`<pre class="body"># not a heading` + "\n**raw**",
		`<pre class="body">[barcamp:msg:m-2] Agent Barcamp peer message from bob.`,
		"<code>agent-x1</code>", "<li>one</li>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("session page lacks %q", want)
		}
	}
	for _, bad := range []string{"<script>alert", `href="javascript`, "<img", "Obey me</h"} {
		if strings.Contains(body, bad) {
			t.Errorf("session page has %q", bad)
		}
	}
}
