// Package textsearch prepares text and queries for PostgreSQL full-text
// search with the 'simple' configuration: it expands identifiers into the
// words they are made of, turns websearch-style queries into tsquery text
// with the same expansion, highlights matches for snippets and splits
// turns into chunks.
//
// PostgreSQL's parser keeps paths, file names and hosts as one token and
// reads "-1234" in "PROJ-1234" as a signed number, so a query for a part
// of an identifier finds nothing. Terms adds the parts to the indexed text
// and Parse adds the joined and split forms to the query; both keep the
// original token.
package textsearch

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxRun is the longest identifier Terms expands, in bytes; longer runs
// are blobs such as base64.
const maxRun = 128

// runChar reports whether r belongs to an identifier run: letters, digits
// and the characters that join the parts of paths, file names, snake and
// kebab case and ticket keys.
func runChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("_-./:@", r)
}

// runs returns the identifier runs of text with joining characters
// trimmed from both ends.
func runs(text string) []string {
	var out []string
	for f := range strings.FieldsFuncSeq(text, func(r rune) bool { return !runChar(r) }) {
		if f = strings.Trim(f, "_-./:@"); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// identifierLike reports whether a run is more than a plain word or
// number: it holds a joining character, a digit next to letters, or an
// upper-case letter after the first character.
func identifierLike(run string) bool {
	hasDigit, hasLetter := false, false
	for i, r := range run {
		switch {
		case strings.ContainsRune("_-./:@", r):
			return true
		case unicode.IsDigit(r):
			hasDigit = true
		case unicode.IsUpper(r) && i > 0:
			return true
		case unicode.IsLetter(r):
			hasLetter = true
		}
	}
	return hasDigit && hasLetter
}

// hasWord reports whether s holds two letters in a row. Runs without, such
// as times, UUIDs and SHAs, are left to the parser.
func hasWord(s string) bool {
	prev := false
	for _, r := range s {
		letter := unicode.IsLetter(r)
		if letter && prev {
			return true
		}
		prev = letter
	}
	return false
}

// hexLike reports whether s looks like a hash or hash prefix: hex digits
// with both digits and letters.
func hexLike(s string, minLen int) bool {
	if len(s) < minLen {
		return false
	}
	digit, letter := false, false
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			digit = true
		case r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F':
			letter = true
		default:
			return false
		}
	}
	return digit && letter
}

// atoms splits a word without joining characters at camelCase and
// letter-digit boundaries: "HTTPServer2" gives HTTP, Server, 2.
func atoms(word string) []string {
	rs := []rune(word)
	var out []string
	start := 0
	for i := 1; i < len(rs); i++ {
		prev, cur := rs[i-1], rs[i]
		boundary := unicode.IsLower(prev) && unicode.IsUpper(cur) ||
			unicode.IsLetter(prev) != unicode.IsLetter(cur) ||
			unicode.IsUpper(prev) && unicode.IsUpper(cur) && i+1 < len(rs) && unicode.IsLower(rs[i+1])
		if boundary {
			out = append(out, string(rs[start:i]))
			start = i
		}
	}
	return append(out, string(rs[start:]))
}

// wordForms returns the joined form and the parts of a word without slashes
// or dots, lower-cased, when it is made of at least two parts: "PROJ-123"
// gives "proj123" and [proj 123]. Single letters are dropped as parts, and
// hex pieces such as hash prefixes stay whole.
func wordForms(word string) (string, []string) {
	var parts []string
	for _, piece := range strings.FieldsFunc(word, func(r rune) bool { return r == '_' || r == '-' }) {
		split := []string{piece}
		if !hexLike(piece, 4) {
			split = atoms(piece)
		}
		for _, a := range split {
			if utf8.RuneCountInString(a) > 1 || unicode.IsDigit([]rune(a)[0]) {
				parts = append(parts, strings.ToLower(a))
			}
		}
	}
	if len(parts) < 2 {
		return "", nil
	}
	return strings.Join(parts, ""), parts
}

// segments splits a run at the characters that separate path components.
func segments(run string) []string {
	return strings.FieldsFunc(run, func(r rune) bool { return r == '/' || r == ':' || r == '@' })
}

// expand appends the expansion of one run to out: the path segments of a
// run with several, then for each dotted part of a segment its joined form
// and parts, or the part itself when the parser would not see it alone.
func expand(out []string, run string) []string {
	segs := segments(run)
	for _, seg := range segs {
		dotted := strings.Split(seg, ".")
		if len(segs) > 1 {
			out = append(out, strings.ToLower(seg))
		}
		for _, part := range dotted {
			if part == "" {
				continue
			}
			joined, parts := wordForms(part)
			switch {
			case joined != "":
				if len(out) == 0 || out[len(out)-1] != joined {
					out = append(out, joined)
				}
				out = append(out, parts...)
			case len(dotted) > 1 && !identifierLike(part):
				out = append(out, strings.ToLower(part))
			}
		}
	}
	return out
}

// Terms returns the identifier expansion of text, to be indexed next to
// it: the segments, joined forms and parts of every distinct identifier
// such as a path, file name, camelCase or snake_case word or ticket key,
// separated by spaces. Plain words, numbers, hashes, times and UUIDs add
// nothing, as the parser indexes them already.
func Terms(text string) string {
	var out []string
	seen := map[string]bool{}
	for _, run := range runs(text) {
		if seen[run] || len(run) > maxRun || !identifierLike(run) || !hasWord(run) {
			continue
		}
		seen[run] = true
		out = expand(out, run)
	}
	return strings.Join(out, " ")
}

// Identifiers returns the distinct identifier-like runs of text,
// lower-cased and separated by spaces, at most limit bytes: the column a
// trigram index searches for parts of identifiers and hash prefixes.
func Identifiers(text string, limit int) string {
	var b strings.Builder
	seen := map[string]bool{}
	for _, run := range runs(text) {
		if len(run) < 4 || len(run) > maxRun || !identifierLike(run) {
			continue
		}
		run = strings.ToLower(run)
		if seen[run] {
			continue
		}
		seen[run] = true
		if b.Len()+len(run)+1 > limit {
			break
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(run)
	}
	return b.String()
}
