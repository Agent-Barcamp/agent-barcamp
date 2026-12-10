package connector

import (
	"sort"
	"sync"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/redact"
)

// The connector checks every text with the engine that redacts workstation
// transcripts, so it withholds what workstation capture would redact.

var (
	redactorOnce sync.Once
	redactor     *redact.Redactor
	redactorErr  error
)

func sharedRedactor() (*redact.Redactor, error) {
	redactorOnce.Do(func() { redactor, redactorErr = redact.New(redact.Options{}) })
	return redactor, redactorErr
}

// scanSecrets returns the names of the rules a text matches, sorted. When
// the engine cannot start, every text counts as a hit.
func scanSecrets(text string) []string {
	r, err := sharedRedactor()
	if err != nil {
		return []string{"scanner-unavailable"}
	}
	return r.Scan(text)
}

// redactEntries redacts a turn's entries together before they are recorded.
func redactEntries(entries []api.TranscriptEntry) []api.TranscriptEntry {
	r, err := sharedRedactor()
	if err != nil {
		return nil
	}
	parts := make([]string, len(entries))
	for i, e := range entries {
		parts[i] = e.Content
	}
	out, counts := r.Redact(parts)
	for i := range entries {
		entries[i].Content = out[i]
		for rule, n := range counts[i] {
			entries[i].Redactions = append(entries[i].Redactions, api.Redaction{Rule: rule, Count: n})
		}
		rs := entries[i].Redactions
		sort.Slice(rs, func(a, b int) bool { return rs[a].Rule < rs[b].Rule })
	}
	return entries
}
