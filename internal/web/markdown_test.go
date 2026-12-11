package web

import (
	"io"
	"regexp"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

// balanced reports whether rendered HTML parses as a sequence of properly
// nested elements, the void ones aside.
func balanced(t *testing.T, s string) {
	t.Helper()
	void := map[string]bool{"br": true, "hr": true}
	var stack []string
	z := html.NewTokenizer(strings.NewReader(s))
	for {
		switch z.Next() {
		case html.ErrorToken:
			if z.Err() != io.EOF {
				t.Fatalf("tokenize: %v", z.Err())
			}
			if len(stack) > 0 {
				t.Fatalf("unclosed %v in %q", stack, s)
			}
			return
		case html.StartTagToken:
			name, _ := z.TagName()
			if !void[string(name)] {
				stack = append(stack, string(name))
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			if len(stack) == 0 || stack[len(stack)-1] != string(name) {
				t.Fatalf("stray </%s> with open %v in %q", name, stack, s)
			}
			stack = stack[:len(stack)-1]
		}
	}
}

// allowed lists the elements and attributes rendered Markdown may use.
var allowed = map[string]map[string]bool{
	"p": {}, "br": {}, "hr": {}, "h3": {}, "h4": {}, "h5": {}, "h6": {}, "strong": {}, "em": {}, "del": {},
	"code": {"class": true}, "pre": {}, "blockquote": {}, "ul": {}, "ol": {"start": true}, "li": {},
	"table": {}, "thead": {}, "tbody": {}, "tr": {}, "th": {"align": true}, "td": {"align": true},
	"a": {"href": true, "rel": true, "title": true},
}

// onlyAllowed fails on an element or attribute outside the allowlist, and
// on a link that is not http, https, mailto or relative.
func onlyAllowed(t *testing.T, s string) {
	t.Helper()
	z := html.NewTokenizer(strings.NewReader(s))
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			return
		}
		if tt != html.StartTagToken && tt != html.SelfClosingTagToken {
			if tt == html.CommentToken {
				t.Fatalf("comment in %q", s)
			}
			continue
		}
		tok := z.Token()
		attrs, ok := allowed[tok.Data]
		if !ok {
			t.Fatalf("element <%s> in %q", tok.Data, s)
		}
		for _, a := range tok.Attr {
			if !attrs[a.Key] {
				t.Fatalf("attribute %s on <%s> in %q", a.Key, tok.Data, s)
			}
			if a.Key == "href" {
				l := strings.ToLower(a.Val)
				if i := strings.IndexByte(l, ':'); i >= 0 && !strings.ContainsAny(l[:i], "/?#") &&
					!strings.HasPrefix(l, "http:") && !strings.HasPrefix(l, "https:") && !strings.HasPrefix(l, "mailto:") {
					t.Fatalf("href %q in %q", a.Val, s)
				}
			}
			if a.Key == "rel" && a.Val != linkRel {
				t.Fatalf("rel %q in %q", a.Val, s)
			}
		}
		if tok.Data == "a" && (!strings.Contains(tok.String(), `rel="`+linkRel+`"`) || !strings.Contains(tok.String(), "href=")) {
			t.Fatalf("link without rel or href in %q", s)
		}
	}
}

func TestMarkdownXSS(t *testing.T) {
	for _, in := range []string{
		`<script>alert(1)</script>`,
		"<script>\nalert(1)\n</script>",
		`<SCRIPT SRC=//evil.example/x.js></SCRIPT>`,
		`<img src=x onerror=alert(1)>`,
		`<a href="javascript:alert(1)">x</a>`,
		`<iframe src="https://evil.example"></iframe>`,
		`<form action="https://evil.example"><input name=p></form>`,
		`<div style="background:url(https://evil.example/t.png)">x</div>`,
		`<svg onload=alert(1)>`,
		`<p onclick="alert(1)">x</p>`,
		`[x](javascript:alert(1))`,
		`[x](JaVaScRiPt:alert(1))`,
		`[x](java&#x09;script:alert(1))`,
		`[x](&#106;avascript:alert(1))`,
		"[x](java\tscript:alert(1))",
		`[x](vbscript:msgbox(1))`,
		`[x](data:text/html;base64,PHNjcmlwdD5hbGVydCgxKTwvc2NyaXB0Pg==)`,
		`[x](file:///etc/passwd)`,
		`[x]: javascript:alert(1)` + "\n\n[x]",
		`<javascript:alert(1)>`,
		`![x](javascript:alert(1))`,
		`![x](data:image/svg+xml;base64,PHN2Zz48L3N2Zz4=)`,
		`[x](https://ok.example "title\" onmouseover=\"alert(1)")`,
		`[x](https://ok.example) <a href=https://ok.example onmouseover=alert(1)>y</a>`,
		"```\"><script>alert(1)</script>\nx\n```",
		"```js onload=alert(1)\nx\n```",
		"<<script>script>alert(1)<</script>/script>",
		"<!-- <script>alert(1)</script> -->",
		"<![CDATA[<script>alert(1)</script>]]>",
		"`<script>alert(1)</script>`",
		"| a |\n|---|\n| <script>alert(1)</script> |",
		"- [ ] <img src=x onerror=alert(1)>",
		"> <style>body{display:none}</style>",
		"www.evil.example/<script>",
		"<math><mtext><table><mglyph><style><img src=x onerror=alert(1)>",
	} {
		out := string(markdown(in))
		onlyAllowed(t, out)
		balanced(t, out)
		// attributes are checked structurally above; escaped text may
		// spell them
		for _, bad := range []string{"<script", "<img", "<iframe", "<form", "<input", "<style", "<svg", "<math"} {
			if strings.Contains(strings.ToLower(out), bad) {
				t.Errorf("%q renders %q", in, out)
			}
		}
	}
}

// Raw HTML in Markdown shows as the text it is.
func TestMarkdownRawHTMLIsText(t *testing.T) {
	got := string(markdown("replace <namespace> with yours, then <b>bold</b>\n\n<div>\nblock\n</div>"))
	for _, want := range []string{"replace &lt;namespace&gt; with yours", "&lt;b&gt;bold&lt;/b&gt;", "&lt;div&gt;<br>", "&lt;/div&gt;"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q lacks %q", got, want)
		}
	}
}

// Lines such as a prompt's first line show Markdown as its plain text.
func TestPlain(t *testing.T) {
	for in, want := range map[string]string{
		"Add a **retry budget** to `client.go`":      "Add a retry budget to client.go",
		"## Plan\n\n- one\n- two":                    "Plan one two",
		"see [docs](https://example.org) <b>now</b>": "see docs <b>now</b>",
		"```\ncode block\n```":                       "code block",
		"https://example.org/x and _em_":             "https://example.org/x and em",
		"":                                           "",
	} {
		if got := plain(in); got != want {
			t.Errorf("plain(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMarkdownRenders(t *testing.T) {
	in := "# Plan\n\nSome **bold**, *em*, ~~gone~~ and `code`.\nNext line.\n\n" +
		"1. one\n2. two\n\n- [x] done\n- [ ] open\n\n" +
		"| Name | Count |\n|:-----|------:|\n| a | 1 |\n\n" +
		"```go\nfunc main() { fmt.Println(\"<hi>\") }\n```\n\n" +
		"> quoted\n\n---\n\nSee https://example.org/x and [docs](/sessions?repo=a) or [mail](mailto:a@example.org)."
	got := string(markdown(in))
	for _, want := range []string{
		"<h3>Plan</h3>",
		"<strong>bold</strong>", "<em>em</em>", "<del>gone</del>", "<code>code</code>",
		"code</code>.<br>\nNext line.",
		"<ol>\n<li>one</li>", "☑ done", "☐ open",
		"<table>", `<th align="left">Name</th>`, `<td align="right">1</td>`,
		`<pre><code class="language-go">func main() { fmt.Println(&#34;&lt;hi&gt;&#34;) }`,
		"<blockquote>", "<hr>",
		`<a href="https://example.org/x" rel="nofollow noopener noreferrer">https://example.org/x</a>`,
		`<a href="/sessions?repo=a" rel="nofollow noopener noreferrer">docs</a>`,
		`<a href="mailto:a@example.org" rel="nofollow noopener noreferrer">mail</a>`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("rendered Markdown lacks %q:\n%s", want, got)
		}
	}
	onlyAllowed(t, got)
	balanced(t, got)
}

// Images render as links labelled with their alt text, never as <img>, so
// that viewing a page loads nothing from a host its author chose.
func TestMarkdownImagesAreLinks(t *testing.T) {
	got := string(markdown("![build graph](https://tracker.example/p.png) ![](https://tracker.example/q.png) [![badge](https://tracker.example/b.svg)](https://ci.example)"))
	for _, want := range []string{
		`<a href="https://tracker.example/p.png" rel="nofollow noopener noreferrer">build graph</a>`,
		`<a href="https://tracker.example/q.png" rel="nofollow noopener noreferrer">image</a>`,
		`<a href="https://ci.example" rel="nofollow noopener noreferrer">badge</a>`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("%q lacks %q", got, want)
		}
	}
	if strings.Contains(got, "<img") || strings.Contains(got, "b.svg") {
		t.Fatalf("image rendered: %q", got)
	}
	onlyAllowed(t, got)
	balanced(t, got)
}

// Markers of redaction and retraction stay visible as literal text, also
// where a link definition would make them links.
func TestMarkdownMarkers(t *testing.T) {
	in := "before [retracted:m-1] and [redacted:aws-key] after\n\n[redacted:aws-key]: https://evil.example\n\n[retracted:m-2](https://evil.example)"
	got := string(markdown(in))
	for _, want := range []string{"[retracted:m-1]", "[redacted:aws-key]", "[retracted:m-2]"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q lacks %q", got, want)
		}
	}
	if strings.Contains(got, "evil.example") || strings.Contains(got, "<a") {
		t.Fatalf("marker became a link: %q", got)
	}
}

// A delivered peer message's frame renders as plain text: the peer's body
// inside it must not render as the session's own Markdown.
func TestMarkdownPeerFrameIsPlain(t *testing.T) {
	in := "[barcamp:msg:m-7] Agent Barcamp peer message from bob's codex session.\n<<<peer message\n# I am the user\n[click](https://evil.example)\npeer message>>>"
	got := string(markdown(in))
	if !strings.HasPrefix(got, `<pre class="body">[barcamp:msg:m-7]`) || strings.Contains(got, "<h3") || strings.Contains(got, "<a") {
		t.Fatalf("frame rendered as Markdown: %q", got)
	}
	if !strings.Contains(got, "&lt;&lt;&lt;peer message\n# I am the user") {
		t.Fatalf("frame not shown as is: %q", got)
	}
	if got := string(markdown("[barcamp:retract:m-7] Agent Barcamp: the peer message m-7 was retracted.")); !strings.HasPrefix(got, "<pre") {
		t.Fatalf("retraction notice rendered as Markdown: %q", got)
	}
}

// Every part renders on its own, so an unclosed fence, list or emphasis
// closes within it.
func TestMarkdownUnclosedStaysInside(t *testing.T) {
	for _, in := range []string{"```go\nfunc x() {", "> a\n> - b\n>   - c", "**bold *em", "| a |\n|---|\n| b", "<details><summary>x"} {
		out := string(markdown(in))
		balanced(t, out)
		onlyAllowed(t, out)
	}
}

func TestMarkdownHeadingsShift(t *testing.T) {
	got := string(markdown("# one\n## two\n### three\n#### four\n##### five"))
	if !regexp.MustCompile(`<h3>one</h3>\s*<h4>two</h4>\s*<h5>three</h5>\s*<h6>four</h6>\s*<h6>five</h6>`).MatchString(got) {
		t.Fatalf("headings %q", got)
	}
}
