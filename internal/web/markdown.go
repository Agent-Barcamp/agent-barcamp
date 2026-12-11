package web

import (
	"bytes"
	stdhtml "html"
	"html/template"
	"net/url"
	"regexp"
	"strings"

	"github.com/microcosm-cc/bluemonday"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// Markdown in the web UI
//
// Prompts, assistant text, summaries and chat messages are Markdown written
// by many people and their agents, so they are untrusted. They render on
// the server in two steps:
//
//  1. goldmark renders CommonMark with GitHub's tables, strikethrough,
//     autolinks and task lists. Raw HTML shows as literal text, never as
//     markup. Images render as links labelled with their alt text, so a page
//     never loads a remote image that would tell its host who reads it.
//     Task list boxes render as text, not as form inputs. Headings move
//     down two levels to fit under the page's own h1 and h2.
//  2. bluemonday sanitizes the result with an allowlist of the elements
//     and attributes step 1 produces, as defence in depth: links only to
//     http, https, mailto and relative URLs, always rel="nofollow noopener
//     noreferrer"; no images, styles, scripts, iframes or forms.
//
// Text holding a peer-message frame or a retraction notice of the helper
// renders as plain preformatted text, so a peer's message body cannot pass
// for the session's own Markdown. Markers such as [retracted:<id>] and
// [redacted:<rule>] stay literal text even where a link definition would
// turn them into links.

// linkRel is the rel of every rendered link.
const linkRel = "nofollow noopener noreferrer"

// frameMarker finds the helper's frames of delivered and retracted peer
// messages.
var frameMarker = regexp.MustCompile(`\[barcamp:(?:msg|retract):[^\]\s]*\]`)

// markerLabel matches the label of a link that is really a marker.
var markerLabel = regexp.MustCompile(`^(?:retracted|redacted|barcamp:msg|barcamp:retract|subagent)[: ]`)

var md = goldmark.New(
	goldmark.WithExtensions(
		extension.NewTable(extension.WithTableCellAlignMethod(extension.TableCellAlignAttribute)),
		extension.Strikethrough,
		extension.Linkify,
		extension.TaskList,
	),
	goldmark.WithParserOptions(parser.WithASTTransformers(util.Prioritized(safeAST{}, 1000))),
	goldmark.WithRendererOptions(
		html.WithHardWraps(),
		renderer.WithNodeRenderers(util.Prioritized(literalHTML{}, 1)),
	),
)

// policy is the allowlist of what goldmark may produce.
var policy = func() *bluemonday.Policy {
	p := bluemonday.NewPolicy()
	p.AllowElements("p", "br", "hr", "h3", "h4", "h5", "h6", "strong", "em", "del", "code", "pre",
		"blockquote", "ul", "ol", "li", "table", "thead", "tbody", "tr", "th", "td")
	p.AllowAttrs("start").Matching(regexp.MustCompile(`^[0-9]{1,9}$`)).OnElements("ol")
	p.AllowAttrs("align").Matching(regexp.MustCompile(`^(?:left|center|right)$`)).OnElements("th", "td")
	p.AllowAttrs("class").Matching(regexp.MustCompile(`^language-[A-Za-z0-9_+#.-]{1,40}$`)).OnElements("code")
	p.AllowAttrs("href").OnElements("a")
	p.AllowAttrs("title").OnElements("a")
	p.AllowAttrs("rel").Matching(regexp.MustCompile(`^` + linkRel + `$`)).OnElements("a")
	p.AllowURLSchemes("http", "https", "mailto")
	p.AllowRelativeURLs(true)
	p.RequireParseableURLs(true)
	p.RequireNoFollowOnLinks(true)
	p.RequireNoReferrerOnLinks(true)
	return p
}()

// markdown renders untrusted Markdown to sanitized HTML.
func markdown(s string) template.HTML {
	var buf bytes.Buffer
	if frameMarker.MatchString(s) || md.Convert([]byte(s), &buf) != nil {
		return template.HTML(`<pre class="body">` + template.HTMLEscapeString(s) + `</pre>`)
	}
	return template.HTML(policy.SanitizeBytes(buf.Bytes()))
}

// safeAST rewrites the parsed document before it renders.
type safeAST struct{}

func (safeAST) Transform(doc *ast.Document, reader text.Reader, _ parser.Context) {
	source := reader.Source()
	// edits run after the walk, which must not see the tree change
	var edits []func()
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.Heading:
			n.Level = min(6, n.Level+2)
		case *ast.Link:
			switch {
			case markerLabel.Match(plainText(n, source)):
				label := "[" + string(plainText(n, source)) + "]"
				edits = append(edits, func() { replaceNode(n, ast.NewString([]byte(label))) })
				return ast.WalkSkipChildren, nil
			case !safeURL(n.Destination):
				edits = append(edits, func() { unwrap(n) })
			default:
				n.SetAttributeString("rel", linkRel)
			}
		case *ast.AutoLink:
			if !safeURL(n.URL(source)) {
				label := string(n.Label(source))
				edits = append(edits, func() { replaceNode(n, ast.NewString([]byte(label))) })
				return ast.WalkSkipChildren, nil
			}
			n.SetAttributeString("rel", linkRel)
		case *ast.Image:
			edits = append(edits, func() { imageLink(n) })
		case *east.TaskCheckBox:
			box := "☐ "
			if n.IsChecked {
				box = "☑ "
			}
			edits = append(edits, func() { replaceNode(n, ast.NewString([]byte(box))) })
		}
		return ast.WalkContinue, nil
	})
	for _, edit := range edits {
		edit()
	}
}

// imageLink replaces an image with a link to it labelled with its alt
// text, or with the alt text alone inside a link or for an unsafe URL.
func imageLink(n *ast.Image) {
	if insideLink(n) || !safeURL(n.Destination) {
		unwrap(n)
		return
	}
	link := ast.NewLink()
	link.Destination, link.Title = n.Destination, n.Title
	link.SetAttributeString("rel", linkRel)
	for c := n.FirstChild(); c != nil; {
		next := c.NextSibling()
		link.AppendChild(link, c)
		c = next
	}
	if !link.HasChildren() {
		link.AppendChild(link, ast.NewString([]byte("image")))
	}
	replaceNode(n, link)
}

// safeURL reports whether a link may point to a URL: http, https, mailto
// or relative. Entities count as what they stand for, as the browser
// would read them.
func safeURL(dest []byte) bool {
	u, err := url.Parse(stdhtml.UnescapeString(string(dest)))
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "", "http", "https", "mailto":
		return true
	}
	return false
}

func replaceNode(old, with ast.Node) {
	old.Parent().ReplaceChild(old.Parent(), old, with)
}

// unwrap replaces a node with its children.
func unwrap(n ast.Node) {
	parent := n.Parent()
	for c := n.FirstChild(); c != nil; {
		next := c.NextSibling()
		parent.InsertBefore(parent, n, c)
		c = next
	}
	parent.RemoveChild(parent, n)
}

// insideLink reports whether a node is part of a link's label.
func insideLink(n ast.Node) bool {
	for p := n.Parent(); p != nil; p = p.Parent() {
		if _, ok := p.(*ast.Link); ok {
			return true
		}
	}
	return false
}

// plainText is the text of a node without markup; line breaks and the
// ends of blocks become newlines.
func plainText(n ast.Node, source []byte) []byte {
	var b bytes.Buffer
	_ = ast.Walk(n, func(c ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			if c.Type() == ast.TypeBlock {
				b.WriteByte('\n')
			}
			return ast.WalkContinue, nil
		}
		switch c := c.(type) {
		case *ast.Text:
			b.Write(c.Segment.Value(source))
			if c.SoftLineBreak() || c.HardLineBreak() {
				b.WriteByte('\n')
			}
		case *ast.String:
			b.Write(c.Value)
		case *ast.AutoLink:
			b.Write(c.Label(source))
		case *ast.RawHTML:
			for i := range c.Segments.Len() {
				seg := c.Segments.At(i)
				b.Write(seg.Value(source))
			}
		case *ast.CodeBlock, *ast.FencedCodeBlock, *ast.HTMLBlock:
			for i := range c.Lines().Len() {
				line := c.Lines().At(i)
				b.Write(line.Value(source))
			}
		case *ast.CodeSpan:
			for g := c.FirstChild(); g != nil; g = g.NextSibling() {
				if t, ok := g.(*ast.Text); ok {
					b.Write(t.Segment.Value(source))
				}
			}
			return ast.WalkSkipChildren, nil
		}
		return ast.WalkContinue, nil
	})
	return b.Bytes()
}

// plain renders Markdown as one line of its text, for places such as a
// prompt's first line or an excerpt where markup would show as noise.
func plain(s string) string {
	src := []byte(s)
	return api.OneLine(string(plainText(md.Parser().Parse(text.NewReader(src)), src)))
}

// literalHTML renders raw HTML in Markdown as the text it is, so that
// agents' "<placeholder>" words and quoted markup stay readable instead of
// vanishing or running.
type literalHTML struct{}

func (literalHTML) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(ast.KindRawHTML, func(w util.BufWriter, source []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			segs := n.(*ast.RawHTML).Segments
			for i := range segs.Len() {
				seg := segs.At(i)
				_, _ = w.Write(util.EscapeHTML(seg.Value(source)))
			}
		}
		return ast.WalkSkipChildren, nil
	})
	reg.Register(ast.KindHTMLBlock, func(w util.BufWriter, source []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		b := n.(*ast.HTMLBlock)
		var src strings.Builder
		for i := range b.Lines().Len() {
			line := b.Lines().At(i)
			src.Write(line.Value(source))
		}
		if b.HasClosure() {
			src.Write(b.ClosureLine.Value(source))
		}
		_, _ = w.WriteString("<p>")
		for i, line := range strings.Split(strings.TrimRight(src.String(), "\n"), "\n") {
			if i > 0 {
				_, _ = w.WriteString("<br>\n")
			}
			_, _ = w.Write(util.EscapeHTML([]byte(line)))
		}
		_, _ = w.WriteString("</p>\n")
		return ast.WalkSkipChildren, nil
	})
}
