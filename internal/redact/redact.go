// Package redact removes secrets from transcript text on the workstation,
// before anything leaves it. It runs Betterleaks with its default
// Gitleaks-format rules, optional local rules in the same format, and its
// own rules for credentialed URLs, provider token prefixes, private key
// blocks and high-entropy strings. It scans the parts of a turn joined into
// one text, so a secret split across entries is found as a whole.
package redact

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/betterleaks/betterleaks/config"
	"github.com/betterleaks/betterleaks/detect"
	"github.com/betterleaks/betterleaks/logging"
	"github.com/rs/zerolog"
)

// Options configure a Redactor.
type Options struct {
	// ExtraRules is a Gitleaks/Betterleaks TOML rule file applied in
	// addition to the default rules; "" for none.
	ExtraRules string
	// EntropyThreshold is the Shannon entropy in bits per character above
	// which a token counts as a secret; default 4.5.
	EntropyThreshold float64
	// EntropyMinLength is the shortest token the entropy check looks at;
	// default 24.
	EntropyMinLength int
}

// rule is one of the redactor's own regular-expression rules. When the
// expression has a group, only the group is replaced.
type rule struct {
	id string
	re *regexp.Regexp
}

var ownRules = []rule{
	// a private key block, also when its end is missing because the text
	// was cut or the block continues in a later entry
	{"private-key-block", regexp.MustCompile(`(?s)-----BEGIN[ A-Z0-9]*PRIVATE KEY(?: BLOCK)?-----.*?(?:-----END[ A-Z0-9]*PRIVATE KEY(?: BLOCK)?-----|\z)`)},
	// scheme://user:password@host keeps the user and host
	{"credentialed-url", regexp.MustCompile(`\b[a-zA-Z][a-zA-Z0-9+.\-]{1,20}://[^\s:/@"'<>]+:([^\s/@"'<>]+)@`)},
	{"provider-token", regexp.MustCompile(`\b(?:ghp_|gho_|ghu_|ghs_|ghr_|github_pat_|glpat-|gldt-|glrt-|glptt-|glsoat-|xox[abposr]-|xapp-|sk-ant-|sk-proj-|sk-svcacct-|sk_live_|rk_live_|sk_test_|AKIA|ASIA|AIza|hf_|npm_|pypi-|dop_v1_|doo_v1_|shpat_|shpss_|whsec_|ya29\.|lin_api_|figd_)[A-Za-z0-9_\-.=]{16,}`)},
	{"bearer-token", regexp.MustCompile(`(?i)\bbearer\s+([A-Za-z0-9\-._~+/]{20,}=*)`)},
}

// tokenRe finds candidates for the entropy check: long runs without the
// separators that prose, paths and URLs use.
var tokenRe = regexp.MustCompile(`[A-Za-z0-9+_\-=]{16,}`)

// Redactor finds and replaces secrets. It is safe for concurrent use.
type Redactor struct {
	mu        sync.Mutex
	detectors []*detect.Detector
	threshold float64
	minLen    int
}

var quietOnce sync.Once

// New returns a redactor with Betterleaks' default rules and, when set,
// the rules of o.ExtraRules.
func New(o Options) (*Redactor, error) {
	quietOnce.Do(func() { logging.Logger = zerolog.Nop() })
	r := &Redactor{threshold: o.EntropyThreshold, minLen: o.EntropyMinLength}
	if r.threshold <= 0 {
		r.threshold = 4.5
	}
	if r.minLen <= 0 {
		r.minLen = 24
	}
	cfg, err := config.Default()
	if err != nil {
		return nil, fmt.Errorf("default rules: %w", err)
	}
	r.detectors = append(r.detectors, detect.NewDetectorContext(context.Background(), cfg, detect.ValidationOptions{}))
	if o.ExtraRules != "" {
		extra, err := config.LoadFile(o.ExtraRules)
		if err != nil {
			return nil, fmt.Errorf("rules in %s: %w", o.ExtraRules, err)
		}
		// rules never call out to verify a secret here
		for id, rl := range extra.Rules {
			rl.ValidateExpr = ""
			extra.Rules[id] = rl
		}
		r.detectors = append(r.detectors, detect.NewDetectorContext(context.Background(), extra, detect.ValidationOptions{}))
	}
	return r, nil
}

// Scan returns the rules that find a secret in text, sorted, each once.
func (r *Redactor) Scan(text string) []string {
	seen := map[string]bool{}
	var rules []string
	for _, s := range r.find(text) {
		if !seen[s.rule] {
			seen[s.rule] = true
			rules = append(rules, s.rule)
		}
	}
	sort.Strings(rules)
	return rules
}

type span struct {
	start, end int
	rule       string
}

// Marker is what replaces a secret found by rule.
func Marker(rule string) string { return "[redacted:" + rule + "]" }

// Redact scans parts as one text, joined by newlines, and returns them with
// every secret replaced by Marker(rule), and per part the number of
// replacements per rule. Counts never say what was replaced.
func (r *Redactor) Redact(parts []string) ([]string, []map[string]int) {
	text := strings.Join(parts, "\n")
	spans := r.find(text)
	out := make([]string, len(parts))
	counts := make([]map[string]int, len(parts))
	offset := 0
	k := 0
	for i, p := range parts {
		start, end := offset, offset+len(p)
		offset = end + 1
		for k < len(spans) && spans[k].end <= start {
			k++
		}
		var b strings.Builder
		pos := start
		for j := k; j < len(spans) && spans[j].start < end; j++ {
			s := spans[j]
			from, to := max(s.start, start), min(s.end, end)
			if from < pos || from >= to {
				continue
			}
			b.WriteString(text[pos:from])
			b.WriteString(Marker(s.rule))
			if counts[i] == nil {
				counts[i] = map[string]int{}
			}
			counts[i][s.rule]++
			pos = to
		}
		b.WriteString(text[pos:end])
		out[i] = b.String()
	}
	return out, counts
}

// find returns the secrets' spans in text, sorted and without overlaps.
func (r *Redactor) find(text string) []span {
	var spans []span
	all := func(needle, rule string) bool {
		found := false
		for i := 0; needle != ""; {
			j := strings.Index(text[i:], needle)
			if j < 0 {
				break
			}
			spans = append(spans, span{i + j, i + j + len(needle), rule})
			i += j + len(needle)
			found = true
		}
		return found
	}
	r.mu.Lock()
	var lineStarts []int
	for _, d := range r.detectors {
		for _, f := range d.DetectString(text) {
			// every occurrence of the secret goes, not only the one found
			if len(f.Secret) >= 6 && all(f.Secret, f.RuleID) {
				continue
			}
			if len(f.Match) >= 6 && all(f.Match, f.RuleID) {
				continue
			}
			// a secret found only after decoding: take the location
			if lineStarts == nil {
				lineStarts = lineOffsets(text)
			}
			if s, ok := locate(lineStarts, len(text), f.StartLine, f.StartColumn, f.EndLine, f.EndColumn); ok {
				spans = append(spans, span{s[0], s[1], f.RuleID})
			}
		}
	}
	r.mu.Unlock()
	for _, rl := range ownRules {
		for _, m := range rl.re.FindAllStringSubmatchIndex(text, -1) {
			s, e := m[0], m[1]
			if len(m) >= 4 && m[2] >= 0 {
				s, e = m[2], m[3]
			}
			spans = append(spans, span{s, e, rl.id})
		}
	}
	for _, m := range tokenRe.FindAllStringIndex(text, -1) {
		tok := text[m[0]:m[1]]
		if len(tok) >= r.minLen && hasLetterAndDigit(tok) && entropy(tok) > r.threshold {
			spans = append(spans, span{m[0], m[1], "high-entropy"})
		}
	}
	return merge(spans)
}

// merge sorts spans and joins overlapping ones; the earlier span's rule
// names the joined one.
func merge(spans []span) []span {
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].start != spans[j].start {
			return spans[i].start < spans[j].start
		}
		return spans[i].end > spans[j].end
	})
	var out []span
	for _, s := range spans {
		if n := len(out); n > 0 && s.start < out[n-1].end {
			out[n-1].end = max(out[n-1].end, s.end)
			continue
		}
		out = append(out, s)
	}
	return out
}

func lineOffsets(s string) []int {
	offsets := []int{0}
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			offsets = append(offsets, i+1)
		}
	}
	return offsets
}

// locate turns a finding's 1-based lines and columns into byte offsets.
func locate(lines []int, size, startLine, startCol, endLine, endCol int) ([2]int, bool) {
	if startLine < 1 || endLine < startLine || endLine > len(lines) || startCol < 1 {
		return [2]int{}, false
	}
	s := lines[startLine-1] + startCol - 1
	e := lines[endLine-1] + endCol
	if s < 0 || e > size || s >= e {
		return [2]int{}, false
	}
	return [2]int{s, e}, true
}

func hasLetterAndDigit(s string) bool {
	letter, digit := false, false
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
			digit = true
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			letter = true
		}
	}
	return letter && digit
}

// entropy is the Shannon entropy of s in bits per character.
func entropy(s string) float64 {
	var freq [256]int
	for i := 0; i < len(s); i++ {
		freq[s[i]]++
	}
	var h float64
	n := float64(len(s))
	for _, c := range freq {
		if c > 0 {
			p := float64(c) / n
			h -= p * math.Log2(p)
		}
	}
	return h
}
