package web_test

import (
	"io"
	"net/http"

	"regexp"
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// The header shows the mark, the wordmark and the page's section.
func TestHeader(t *testing.T) {
	a := newApp(t, options{})
	alice := a.login("alice")
	_, body, _ := alice.get("/sessions")
	for _, want := range []string{
		`<svg class="brand-mark"`, `fill="#E8833A"`, `<span class="wordmark">Agent Barcamp</span>`,
		`<a href="/sessions" aria-current="page">Sessions</a>`, `<a href="/responsibilities">Responsibilities</a>`, `<span class="who">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("header lacks %s", want)
		}
	}
	if strings.Contains(body, "Rooms") || strings.Contains(body, `href="/rooms`) {
		t.Error("the header still leads to rooms")
	}
}

// Every message kind carries its glyph in a square and its name in a pill.
func TestMessageBadges(t *testing.T) {
	a := newApp(t, options{})
	_, here := a.inRepo("dev:alice:acme-devs", "a1", "acme/api")
	alice := a.login("alice", "acme-devs")

	glyphs := map[api.MessageKind]string{api.KindQuestion: "?", api.KindAnswer: "=", api.KindWarning: "!", api.KindNote: "·"}
	// The badges say what the composer says.
	labels := map[api.MessageKind]string{api.KindQuestion: "Ask", api.KindAnswer: "Answer", api.KindWarning: "Warning", api.KindNote: "Note"}
	posted := map[api.MessageKind]string{}
	for kind := range glyphs {
		req := api.PostMessageRequest{Kind: kind, Scope: &here, Body: "a " + string(kind)}
		if kind == api.KindAnswer {
			q := a.postAs(aliceDev, api.PostMessageRequest{Kind: api.KindQuestion, Scope: &here, Body: "what?"})
			req.Scope, req.ThreadID = nil, q.ID
		}
		posted[kind] = a.postAs(aliceDev, req).ID
	}
	for kind, glyph := range glyphs {
		_, body, _ := alice.get("/messages/" + posted[kind])
		badge := `<span class="badge"><span class="glyph" aria-hidden="true">` + glyph + `</span><span class="kind" title="Message kind">` + labels[kind] + `</span></span>`
		if !strings.Contains(body, `<article class="msg kind-`+string(kind)+`"`) || !strings.Contains(body, badge) {
			t.Errorf("no %s badge in %s", kind, body)
		}
	}
}

// A scope's page shows who is around the fire, with the count in the polled
// part.
func TestAroundTheFire(t *testing.T) {
	a := newApp(t, options{})
	sess, _ := a.inRepo("dev:alice:acme-devs", "a1", "acme/api")
	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/responsibilities?scope=repo:acme/api")
	_, frag, _ := alice.get("/presence?repo=acme/api", "HX-Request", "true")
	for _, page := range []string{body, frag} {
		for _, want := range []string{`<h2 id="presence-h">Around the fire · 1</h2>`, `<li class="seat">`, `<span class="dot dot-`, `href="/sessions/` + sess.ID + `"`, "Ticket: ABC-1"} {
			if !strings.Contains(page, want) {
				t.Errorf("presence lacks %s: %s", want, page)
			}
		}
	}
	// a ticket has its own
	a.postAs(aliceDev, api.PostMessageRequest{SessionID: sess.ID, Kind: api.KindNote, Body: "on it",
		Scope: &api.Scope{Kind: api.ScopeTicket, Key: "ABC-1"}})
	a.declare(aliceDev, sess.ID, api.WorkingOn, "ticket:ABC-1")
	_, body, _ = alice.get("/responsibilities?scope=ticket:ABC-1")
	if !strings.Contains(body, `hx-get="/presence?ticket=ABC-1"`) || !strings.Contains(body, `href="/sessions/`+sess.ID+`"`) {
		t.Errorf("ticket page: %s", body)
	}
	// and an alert none
	if _, body, _ = alice.get("/responsibilities?scope=alert:DiskFull"); strings.Contains(body, "Around the fire") {
		t.Errorf("alert page has presence: %s", body)
	}
}

// The fonts come from this server, typed and cached for good, and the
// style sheet names only fonts that exist.
func TestFonts(t *testing.T) {
	a := newApp(t, options{})
	resp, err := a.ts.Client().Get(a.url + "/static/style.css")
	if err != nil {
		t.Fatal(err)
	}
	css, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	urls := regexp.MustCompile(`url\("(fonts/[^"]+\.woff2)"\)`).FindAllStringSubmatch(string(css), -1)
	if len(urls) != 6 {
		t.Fatalf("style.css names %d fonts, want 6", len(urls))
	}
	for _, u := range urls {
		resp, err := a.ts.Client().Get(a.url + "/static/" + u[1])
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "font/woff2" ||
			resp.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
			t.Errorf("%s: %d %s %s", u[1], resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Cache-Control"))
		}
	}
	for _, license := range []string{"inter", "space-grotesk", "jetbrains-mono"} {
		resp, err := a.ts.Client().Get(a.url + "/static/fonts/" + license + ".LICENSE")
		if err != nil {
			t.Fatal(err)
		}
		text, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if !strings.Contains(string(text), "SIL Open Font License") {
			t.Errorf("%s licence missing", license)
		}
	}
	// same-origin fonts only
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "font-src 'self';") {
		t.Errorf("CSP %q", csp)
	}
}

// The style sheet is built on the palette's custom properties and
// redefines them for dark mode.
func TestStyleSheetPalette(t *testing.T) {
	a := newApp(t, options{})
	resp, err := a.ts.Client().Get(a.url + "/static/style.css")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	css := string(data)
	light, dark, ok := strings.Cut(css, "@media (prefers-color-scheme: dark)")
	if !ok {
		t.Fatal("no dark mode")
	}
	for _, prop := range []string{"--bg:", "--surface:", "--border:", "--text:", "--muted:", "--link:", "--ember-ui:",
		"--ok-bg:", "--attention-bg:", "--question-bg:", "--note-bg:", "--button-bg:", "--danger-bg:"} {
		if !strings.Contains(light, prop) || !strings.Contains(dark, prop) {
			t.Errorf("%s is not defined in both modes", prop)
		}
	}
	for _, want := range []string{"color-scheme: light dark", "#FAF8F4", "#121826", "outline: 2px solid var(--ember-ui)"} {
		if !strings.Contains(css, want) {
			t.Errorf("style.css lacks %s", want)
		}
	}
}

// A message of a session names its handle, person and ticket as fields of
// their own.
func TestMessageShowsTheTicket(t *testing.T) {
	a := newApp(t, options{})
	sess, here := a.inRepo("dev:alice:acme-devs", "a1", "acme/api")
	m := a.postAs(aliceDev, api.PostMessageRequest{SessionID: sess.ID, Kind: api.KindNote, Scope: &here, Body: "hi"})
	alice := a.login("alice", "acme-devs")
	_, body, _ := alice.get("/messages/" + m.ID)
	want := regexp.MustCompile(`>` + sess.SessionHandle + `</a> · <span class="author">[^<]+</span> · ABC-1 · `)
	if !want.MatchString(body) {
		t.Errorf("no %s in %s", want, body)
	}
}
