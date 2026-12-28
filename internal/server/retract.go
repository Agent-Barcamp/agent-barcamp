package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

// Timing and limits of retraction from transcripts.
const (
	// retractPoll is how often the retraction loop looks for due jobs
	// without being woken.
	retractPoll = time.Minute
	// retractLease is how long one replica holds a job it runs.
	retractLease = 10 * time.Minute
	// retractAttempts is how often a failing job runs before the message
	// is deleted without redacting the rest: its text must not outlive the
	// deletion for long.
	retractAttempts = 8
	// retractTurnTries is how often one turn is read again when an upload
	// changed it while it was redacted.
	retractTurnTries = 5
	// minRetractedBody is the shortest normalised text searched for outside
	// the message's own frame. Shorter texts ("ok", "yes") would redact
	// unrelated words.
	minRetractedBody = 16
)

// Helpers before 0.9.0 framed a delivered message as "[barcamp:msg:<id>]
// ... <<<peer message\n<body>\npeer message>>>" and escaped the end marker
// inside the body; transcripts keep such frames. Later helpers deliver a
// notice with the tag and no body (see agent.WakeNotice), which loses only
// its tag.
const (
	frameEnd       = "\npeer message>>>"
	frameEndInBody = "peer message> >>"
	tagPrefix      = "[barcamp:msg:"
)

var (
	unsafeTagChars = regexp.MustCompile(`[^A-Za-z0-9._-]`)
	tagPattern     = regexp.MustCompile(`\[barcamp:msg:([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\]`)
)

// messageTag is the tag that starts the helper's frame of a message, as
// agent.MessageMarker writes it.
func messageTag(messageID string) string {
	return tagPrefix + unsafeTagChars.ReplaceAllString(messageID, "_") + "]"
}

// retractedMarker replaces the redacted text.
func retractedMarker(messageID string) string { return "[retracted:" + messageID + "]" }

// needles are the forms in which a message's texts (body and subject) appear
// in transcripts, longest first: the normalised text (line endings as \n, surrounding
// space trimmed), as the helper's frame escapes it, and as a JSON string
// (a tool call's input). Texts shorter than minRetractedBody give none.
type needles []string

func newNeedles(texts ...string) needles {
	var out needles
	for _, text := range texts {
		norm := strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
		if len(norm) < minRetractedBody {
			continue
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(norm)
		quoted := strings.TrimSuffix(buf.String(), "\n")
		out = append(out, norm, strings.ReplaceAll(norm, "peer message>>>", frameEndInBody), quoted[1:len(quoted)-1])
	}
	slices.SortFunc(out, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
	return slices.Compact(out)
}

// redactText replaces the helper's frames of the message, from the tag
// through the frame's end, and every occurrence of the needles with
// [retracted:<id>], and counts the replacements. A frame cut short (no end
// before the next frame) loses only its tag. Redacted text is left as is,
// so running it again changes nothing.
func redactText(s, messageID string, ns needles) (string, int) {
	repl, tag := retractedMarker(messageID), messageTag(messageID)
	n := 0
	if strings.Contains(s, tag) {
		var b strings.Builder
		rest := s
		for {
			i := strings.Index(rest, tag)
			if i < 0 {
				break
			}
			b.WriteString(rest[:i])
			b.WriteString(repl)
			n++
			after := rest[i+len(tag):]
			if j := strings.Index(after, frameEnd); j >= 0 && !strings.Contains(after[:j], tagPrefix) {
				after = after[j+len(frameEnd):]
			}
			rest = after
		}
		b.WriteString(rest)
		s = b.String()
	}
	for _, needle := range ns {
		if strings.Contains(repl, needle) {
			continue
		}
		if c := strings.Count(s, needle); c > 0 {
			s = strings.ReplaceAll(s, needle, repl)
			n += c
		}
	}
	return s, n
}

// redactEntries redacts the message from the entries in place and reports
// whether anything changed.
func redactEntries(entries []api.TranscriptEntry, messageID string, ns needles) bool {
	changed := false
	for i := range entries {
		if content, n := redactText(entries[i].Content, messageID, ns); n > 0 {
			entries[i].Content, changed = content, true
		}
	}
	return changed
}

// redactUpload redacts deleted messages whose frames appear in uploaded
// entries, so that a turn uploaded after its retraction job ran is stored
// without them. While a message's job waits, its text is redacted too.
func (s *Server) redactUpload(ctx context.Context, entries []api.TranscriptEntry) error {
	seen := map[string]bool{}
	var ids []string
	for _, e := range entries {
		for _, m := range tagPattern.FindAllStringSubmatch(e.Content, -1) {
			if !seen[m[1]] {
				seen[m[1]] = true
				ids = append(ids, m[1])
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	deleted, err := s.Store.RetractedMessages(ctx, ids)
	if err != nil {
		return err
	}
	for id, texts := range deleted {
		redactEntries(entries, id, newNeedles(texts...))
	}
	return nil
}

// wakeRetraction asks the retraction loop to look for due jobs.
func (s *Server) wakeRetraction() {
	select {
	case s.retractWake <- struct{}{}:
	default:
	}
}

// retractLoop runs retraction jobs until ctx ends, woken by deletions and
// otherwise every retractPoll.
func (s *Server) retractLoop(ctx context.Context) {
	ticker := time.NewTicker(retractPoll)
	defer ticker.Stop()
	for {
		for {
			more, err := s.retractOnce(ctx)
			if err != nil && ctx.Err() == nil {
				s.Log.Warn("retraction failed", "err", err)
			}
			if !more || ctx.Err() != nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.retractWake:
		}
	}
}

// retractOnce runs one due retraction job and reports whether there was
// one. The message's text lives in this function's memory only. A failed
// run is retried with backoff; after retractAttempts runs the message is
// deleted anyway.
func (s *Server) retractOnce(ctx context.Context) (bool, error) {
	job, ok, err := s.Store.ClaimRetraction(ctx, retractLease)
	if err != nil || !ok {
		return false, err
	}
	ns, err := s.retractedNeedles(ctx, job.MessageID)
	var oldKeys []string
	if err == nil {
		oldKeys, err = s.redactTranscripts(ctx, job, ns)
	}
	if err != nil && job.Attempts < retractAttempts {
		s.Metrics.retractions.WithLabelValues("error").Inc()
		backoff := min(time.Duration(1<<min(job.Attempts-1, 6))*time.Minute, time.Hour)
		if rerr := s.Store.RetryRetraction(context.WithoutCancel(ctx), job.MessageID, backoff, err); rerr != nil {
			return true, rerr
		}
		return true, err
	}
	if ferr := s.Store.FinishRetraction(context.WithoutCancel(ctx), job.MessageID); ferr != nil {
		return true, errors.Join(err, ferr)
	}
	s.deleteObjects(ctx, oldKeys)
	if err != nil {
		s.Metrics.retractions.WithLabelValues("abandoned").Inc()
		s.Log.Error("retraction abandoned; the message is deleted, some turns may still hold its text",
			"message_id", job.MessageID, "attempts", job.Attempts, "err", err)
		return true, err
	}
	s.Metrics.retractions.WithLabelValues("ok").Inc()
	return true, nil
}

// retractedNeedles reads the texts of a message waiting for its retraction
// job and returns the forms to search for; none once the row is gone, when
// only the frames can still be found.
func (s *Server) retractedNeedles(ctx context.Context, messageID string) (needles, error) {
	texts, err := s.Store.RetractedTexts(ctx, messageID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return newNeedles(texts...), err
}

// redactTranscripts redacts the message from every turn its sessions
// uploaded since it reached them, and returns the object keys the turns
// no longer reference.
func (s *Server) redactTranscripts(ctx context.Context, job store.Retraction, ns needles) ([]string, error) {
	turns, err := s.Store.RetractionTurns(ctx, job)
	if err != nil {
		return nil, err
	}
	var oldKeys []string
	for _, t := range turns {
		for try := 1; ; try++ {
			entries, err := t.Entries(ctx, bodies{s})
			if err != nil {
				return oldKeys, err
			}
			if !redactEntries(entries, job.MessageID, ns) {
				break
			}
			key, err := s.Store.RedactTurn(ctx, t, entries, job.MessageID, bodies{s})
			if errors.Is(err, store.ErrNotFound) {
				break
			}
			if errors.Is(err, store.ErrTurnChanged) && try < retractTurnTries {
				if t, err = s.Store.GetTurn(ctx, t.SessionID, t.TurnSeq); errors.Is(err, store.ErrNotFound) {
					break
				}
				if err != nil {
					return oldKeys, err
				}
				continue
			}
			if err != nil {
				return oldKeys, err
			}
			s.Metrics.turnsRedacted.Inc()
			if key != "" {
				oldKeys = append(oldKeys, key)
			}
			break
		}
	}
	return oldKeys, nil
}
