package textsearch

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// item is a word or a quoted phrase of a query.
type item struct {
	text   string
	phrase bool
}

// clause is one or more items joined by "or".
type clause []item

// Query is a parsed search query in websearch_to_tsquery's syntax: words,
// "quoted phrases", or between items, and -excluded words or phrases.
type Query struct {
	include []clause
	exclude []item
}

// Parse reads a query. It never fails: an unterminated quote ends at the
// end of the query, and a dangling "or" is ignored.
func Parse(q string) Query {
	var (
		out    Query
		pendOr bool
		toks   []struct {
			it      item
			negated bool
		}
	)
	for i := 0; i < len(q); {
		r, size := utf8.DecodeRuneInString(q[i:])
		if unicode.IsSpace(r) {
			i += size
			continue
		}
		negated := false
		if r == '-' && i+1 < len(q) && !unicode.IsSpace(rune(q[i+1])) {
			negated = true
			i++
		}
		var it item
		if i < len(q) && q[i] == '"' {
			end := strings.IndexByte(q[i+1:], '"')
			if end < 0 {
				end = len(q) - i - 1
			}
			it = item{text: strings.TrimSpace(q[i+1 : i+1+end]), phrase: true}
			i += end + 2
		} else {
			end := strings.IndexFunc(q[i:], unicode.IsSpace)
			if end < 0 {
				end = len(q) - i
			}
			it = item{text: q[i : i+end]}
			i += end
		}
		if it.text == "" {
			continue
		}
		toks = append(toks, struct {
			it      item
			negated bool
		}{it, negated})
	}
	for _, t := range toks {
		switch {
		case !t.negated && !t.it.phrase && strings.EqualFold(t.it.text, "or"):
			pendOr = len(out.include) > 0
		case t.negated:
			out.exclude = append(out.exclude, t.it)
			pendOr = false
		case pendOr:
			last := &out.include[len(out.include)-1]
			*last = append(*last, t.it)
			pendOr = false
		default:
			out.include = append(out.include, clause{t.it})
		}
	}
	return out
}

// Positive counts the words and phrases that are not excluded.
func (q Query) Positive() int {
	n := 0
	for _, c := range q.include {
		n += len(c)
	}
	return n
}

// Relaxable reports whether matching any instead of all clauses finds
// more: the query has several clauses.
func (q Query) Relaxable() bool { return len(q.include) > 1 }

// quote writes s as a tsquery operand, which to_tsquery runs through the
// parser: an operand of several tokens becomes a phrase.
func quote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// alternatives returns the tsquery forms that match an item: a phrase as
// written; a hash prefix as a prefix; a word as written, and for an
// identifier also its joined form and its parts as a phrase, or for a path
// all its segments.
func (it item) alternatives() []string {
	if it.phrase {
		return []string{quote(it.text)}
	}
	if hexLike(it.text, 7) {
		return []string{quote(strings.ToLower(it.text)) + ":*"}
	}
	alts := []string{quote(it.text)}
	rs := runs(it.text)
	if len(rs) != 1 || !identifierLike(rs[0]) {
		return alts
	}
	if segs := segments(rs[0]); len(segs) > 1 {
		quoted := make([]string, len(segs))
		for i, s := range segs {
			quoted[i] = quote(strings.ToLower(s))
		}
		return append(alts, strings.Join(quoted, " & "))
	}
	if strings.Contains(rs[0], ".") {
		return alts
	}
	if joined, parts := wordForms(rs[0]); joined != "" {
		quoted := make([]string, len(parts))
		for i, p := range parts {
			quoted[i] = quote(p)
		}
		alts = append(alts, quote(joined), strings.Join(quoted, " <-> "))
	}
	return alts
}

// group joins alternatives with |, in parentheses when there are several.
func group(alts []string) string {
	if len(alts) == 1 {
		return alts[0]
	}
	return "(" + strings.Join(alts, " | ") + ")"
}

// maxPairs is the most clauses whose pairs a relaxed query lists; with more,
// one matching clause is enough.
const maxPairs = 8

// TSQuery returns the query as to_tsquery text for the 'simple'
// configuration. All clauses must match, or for a relaxed query at least
// two of them (any one when the query has two, or more than maxPairs).
// Exclusions apply either way. A query without positive items gives "".
func (q Query) TSQuery(relaxed bool) string {
	groups := q.Clauses()
	if len(groups) == 0 {
		return ""
	}
	var s string
	switch {
	case !relaxed:
		s = strings.Join(groups, " & ")
	case len(groups) >= 3 && len(groups) <= maxPairs:
		var pairs []string
		for i := range groups {
			for j := i + 1; j < len(groups); j++ {
				pairs = append(pairs, groups[i]+" & "+groups[j])
			}
		}
		s = strings.Join(pairs, " | ")
	default:
		s = strings.Join(groups, " | ")
	}
	if relaxed && len(groups) > 1 && len(q.exclude) > 0 {
		s = "(" + s + ")"
	}
	for _, it := range q.exclude {
		s += " & !" + group(it.alternatives())
	}
	return s
}

// Clauses returns each clause of the query as to_tsquery text, for
// ranking a relaxed query by how many of them an item matches.
func (q Query) Clauses() []string {
	out := make([]string, len(q.include))
	for i, c := range q.include {
		var alts []string
		for _, it := range c {
			alts = append(alts, it.alternatives()...)
		}
		out[i] = group(alts)
	}
	return out
}

// Phrase returns the query's words in order as one to_tsquery phrase, so
// that search can rank items holding the exact phrase first. A query of
// one word, or with "or", has no phrase: "".
func (q Query) Phrase() string {
	var (
		parts []string
		words int
	)
	for _, c := range q.include {
		if len(c) > 1 {
			return ""
		}
		parts = append(parts, quote(c[0].text))
		words += len(strings.Fields(c[0].text))
	}
	if words < 2 {
		return ""
	}
	return strings.Join(parts, " <-> ")
}

// FragmentClauses reports for each clause whether it holds one of the
// Fragments, which the trigram index matches in a chunk's identifiers.
func (q Query) FragmentClauses() []bool {
	out := make([]bool, len(q.include))
	for i, c := range q.include {
		for _, it := range c {
			out[i] = out[i] || fragment(it)
		}
	}
	return out
}

// fragment reports whether an item is one of the Fragments.
func fragment(it item) bool {
	return !it.phrase && len(it.text) >= 4 && len(it.text) <= maxRun && identifierLike(it.text)
}

// Fragments returns the identifier-like words of the query, lower-cased,
// that a trigram index can find inside longer identifiers: "searchInd"
// in "internal/searchIndex.go", "proj-12" in "PROJ-1234".
func (q Query) Fragments() []string {
	var out []string
	for _, c := range q.include {
		for _, it := range c {
			if fragment(it) {
				out = append(out, strings.ToLower(it.text))
			}
		}
	}
	return out
}

// needles returns the lower-cased strings that Highlight marks: the
// positive items and the joined forms and parts of identifiers.
func (q Query) needles() []string {
	var out []string
	for _, c := range q.include {
		for _, it := range c {
			out = append(out, asciiLower(it.text))
			if it.phrase {
				continue
			}
			for _, run := range runs(it.text) {
				out = append(out, asciiLower(run))
				if joined, parts := wordForms(run); joined != "" {
					out = append(out, joined)
					out = append(out, parts...)
				}
			}
		}
	}
	return out
}

// asciiLower lower-cases ASCII letters only, which keeps byte offsets.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// wordByte reports whether c continues a word, for the boundaries of
// short needles.
func wordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c >= 0x80
}

// span is a byte range of a match.
type span struct{ from, to int }

// matches returns the non-overlapping matches of the needles in text, the
// longest at each position. Needles shorter than four bytes match whole
// words only.
func (q Query) matches(text string) []span {
	lower := asciiLower(text)
	var out []span
	needles := q.needles()
	for i := 0; i < len(lower); {
		best := 0
		for _, n := range needles {
			if len(n) <= best || !strings.HasPrefix(lower[i:], n) {
				continue
			}
			if len(n) < 4 && (i > 0 && wordByte(lower[i-1]) || i+len(n) < len(lower) && wordByte(lower[i+len(n)])) {
				continue
			}
			best = len(n)
		}
		if best == 0 {
			i++
			continue
		}
		out = append(out, span{i, i + best})
		i += best
	}
	return out
}

// Highlight returns a snippet of text of at most width characters around the
// first match of the query, with matches wrapped in ** and … where text was
// cut; without a match, the start of the text. So that every ** is a
// marker, the text's own ** (Markdown's strong emphasis) are left out, and
// so is a * right next to a match.
func (q Query) Highlight(text string, width int) string {
	text = strings.ReplaceAll(text, "**", "")
	ms := q.matches(text)
	start, end := 0, len(text)
	if utf8.RuneCountInString(text) > width {
		first := 0
		if len(ms) > 0 {
			first = ms[0].from
		}
		// a third of the window before the match, the rest after it
		before := utf8.RuneCountInString(text[:first])
		startRune := max(min(before-width/3, utf8.RuneCountInString(text)-width), 0)
		start = byteOfRune(text, startRune)
		end = byteOfRune(text, startRune+width)
	}
	var b strings.Builder
	if start > 0 {
		b.WriteString("…")
	}
	at := start
	for _, m := range ms {
		if m.from < start || m.to > end {
			continue
		}
		b.WriteString(strings.TrimSuffix(text[min(at, m.from):m.from], "*"))
		b.WriteString("**" + text[m.from:m.to] + "**")
		at = m.to
		if at < end && text[at] == '*' {
			at++
		}
	}
	b.WriteString(text[at:end])
	if end < len(text) {
		b.WriteString("…")
	}
	return b.String()
}

// byteOfRune returns the byte offset of rune n of s, or len(s).
func byteOfRune(s string, n int) int {
	for i := range s {
		if n == 0 {
			return i
		}
		n--
	}
	return len(s)
}
