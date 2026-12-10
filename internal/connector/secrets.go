package connector

import (
	"regexp"
	"sort"
)

// secretRules is a minimal set of credential patterns every text passes
// before it reaches an agent or the room.
//
// TODO: switch to the shared redaction engine (Gitleaks rule files) once it
// lands, so the connector withholds exactly what workstation capture redacts.
var secretRules = []struct {
	name string
	re   *regexp.Regexp
}{
	{"private-key", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY( BLOCK)?-----`)},
	{"aws-access-key", regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{"github-token", regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{22,})\b`)},
	{"gitlab-token", regexp.MustCompile(`\bgl(?:pat|dt|rt|cbt|ptt|oas)-[A-Za-z0-9_\-]{20,}`)},
	{"slack-token", regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{10,}`)},
	{"google-api-key", regexp.MustCompile(`\bAIza[0-9A-Za-z_\-]{35}\b`)},
	{"llm-api-key", regexp.MustCompile(`\bsk-(?:ant-|proj-)?[A-Za-z0-9_\-]{32,}`)},
	{"jwt", regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{10,}\.eyJ[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}`)},
	{"credentialed-url", regexp.MustCompile(`\b[a-z][a-z0-9+.\-]*://[^\s/:@]+:[^\s/@]+@[^\s/]+`)},
	{"password-assignment", regexp.MustCompile(`(?i)\b(?:password|passwd|secret|api[_-]?key|token)\s*[:=]\s*["']?[^\s"']{8,}`)},
}

// scanSecrets returns the names of the rules a text matches, sorted.
func scanSecrets(text string) []string {
	var hits []string
	for _, r := range secretRules {
		if r.re.MatchString(text) {
			hits = append(hits, r.name)
		}
	}
	sort.Strings(hits)
	return hits
}
