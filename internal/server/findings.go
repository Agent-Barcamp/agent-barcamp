package server

import (
	"strings"
	"unicode/utf8"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/scan"
)

// locateFindings says where in a turn's entries the re-scan found what it
// found, without the secret: by the matched text when the scanner reports
// it, else by the line of the scanned text (store.TurnText: one
// "<role>: <content>" block per entry, joined by newlines).
func locateFindings(entries []api.TranscriptEntry, findings []scan.Finding) []api.ScanFinding {
	out := make([]api.ScanFinding, 0, len(findings))
	for _, f := range findings {
		sf := api.ScanFinding{Rule: f.Rule, Hint: maskSecret(f.Secret)}
		if !locateText(entries, f.Secret, &sf) && f.Line > 0 {
			locateLine(entries, f.Line, &sf)
		}
		out = append(out, sf)
	}
	return out
}

// locateText finds secret in the entries' content.
func locateText(entries []api.TranscriptEntry, secret string, sf *api.ScanFinding) bool {
	if secret == "" {
		return false
	}
	for _, e := range entries {
		if i := strings.Index(e.Content, secret); i >= 0 {
			sf.EntryKey, sf.Start, sf.End = e.Key, i, i+len(secret)
			sf.Line = strings.Count(e.Content[:i], "\n") + 1
			return true
		}
	}
	return false
}

// locateLine maps a line of the scanned text to its entry and the line in
// the entry's content.
func locateLine(entries []api.TranscriptEntry, line int, sf *api.ScanFinding) {
	first := 1
	for _, e := range entries {
		lines := strings.Count(e.SubagentText(), "\n") + 1
		if line < first+lines {
			sf.EntryKey, sf.Line = e.Key, line-first+1
			return
		}
		first += lines
	}
}

// maskSecret keeps the first four characters of a secret, at most a third
// of it, followed by "…".
func maskSecret(secret string) string {
	if secret == "" {
		return ""
	}
	keep := min(4, utf8.RuneCountInString(secret)/3)
	r := []rune(secret)
	return string(r[:keep]) + "…"
}
