package server

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Agent-Barcamp/agent-barcamp/internal/scan"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

// Timing of the memory jobs.
const (
	// scanPoll and summaryPoll are how often the scan and summary loops
	// look for work without being woken.
	scanPoll    = 30 * time.Second
	summaryPoll = time.Minute
	// summaryLease is how long one replica holds a session it summarizes.
	summaryLease = 5 * time.Minute
	// summaryAttempts is how often a failing summary is tried.
	summaryAttempts = 3
	// silentSession is how long a session that never ended (its
	// workstation crashed or slept) must be silent before it is summarized.
	silentSession = time.Hour
	// summaryBackoff is the wait after a failed summary.
	summaryBackoff = time.Hour
	// objectBatch is how many queued object deletions one maintenance run
	// works through at most.
	objectBatch = 1000
)

// StartJobs starts the background jobs until ctx ends: maintenance,
// retraction from transcripts, the refresh of people's groups, and the
// re-scan and summaries when they are configured.
func (s *Server) StartJobs(ctx context.Context) {
	go s.maintenanceLoop(ctx)
	go s.retractLoop(ctx)
	if s.Scanner != nil {
		go s.scanLoop(ctx)
	}
	if s.Summarizer != nil {
		go s.summaryLoop(ctx)
	}
	go s.refreshLoop(ctx)
	go s.indexLoop(ctx)
	go s.escalateLoop(ctx)
}

// scanLoop re-scans uploaded turns until ctx ends, woken by uploads and
// otherwise every scanPoll.
func (s *Server) scanLoop(ctx context.Context) {
	ticker := time.NewTicker(scanPoll)
	defer ticker.Stop()
	for {
		for {
			more, err := s.scanOnce(ctx)
			if err != nil && ctx.Err() == nil {
				s.Log.Warn("turn scan failed", "err", err)
			}
			if !more || ctx.Err() != nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.scanWake:
		}
	}
}

// scanOnce scans one waiting turn and reports whether there was one.
func (s *Server) scanOnce(ctx context.Context) (bool, error) {
	turn, ok, err := s.Store.ClaimScan(ctx, 2*s.cfg.ScannerTimeout+time.Minute)
	if err != nil || !ok {
		return false, err
	}
	entries, err := turn.Entries(ctx, bodies{s})
	var findings []scan.Finding
	if err == nil {
		findings, err = s.Scanner.Scan(ctx, store.TurnText(entries))
	}
	if err != nil {
		s.Metrics.scans.WithLabelValues("error").Inc()
		backoff := min(time.Duration(turn.ScanAttempts)*time.Minute, time.Hour)
		if rerr := s.Store.RetryScan(context.WithoutCancel(ctx), turn, backoff); rerr != nil {
			return true, rerr
		}
		return true, err
	}
	quarantined, err := s.Store.FinishScanAt(ctx, turn, scan.Rules(findings), locateFindings(entries, findings))
	if err != nil {
		return true, err
	}
	if quarantined {
		s.Metrics.scans.WithLabelValues("hit").Inc()
	} else {
		s.Metrics.scans.WithLabelValues("clean").Inc()
	}
	return true, nil
}

// summaryLoop writes summaries of ended sessions until ctx ends.
func (s *Server) summaryLoop(ctx context.Context) {
	ticker := time.NewTicker(summaryPoll)
	defer ticker.Stop()
	for {
		for {
			more, err := s.summarizeOnce(ctx)
			if err != nil && ctx.Err() == nil {
				s.Log.Warn("session summary failed", "err", err)
			}
			if !more || ctx.Err() != nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// summarizeOnce summarizes one session that needs it, within the daily
// token budget, and reports whether there was one.
func (s *Server) summarizeOnce(ctx context.Context) (bool, error) {
	now := time.Now()
	used, err := s.Store.SummarizerTokens(ctx, now)
	if err != nil {
		return false, err
	}
	if used >= s.cfg.SummarizerDailyTokens {
		s.Metrics.summaries.WithLabelValues("budget").Inc()
		return false, nil
	}
	sess, ok, err := s.Store.ClaimSummary(ctx, now.Add(-s.cfg.SummaryDelay),
		now.Add(-max(s.cfg.SummaryDelay, silentSession)), summaryLease, summaryAttempts)
	if err != nil || !ok {
		return false, err
	}
	fail := func(err error) (bool, error) {
		s.Metrics.summaries.WithLabelValues("error").Inc()
		if ferr := s.Store.FailSummary(context.WithoutCancel(ctx), sess.ID, summaryBackoff); ferr != nil {
			return true, ferr
		}
		return true, err
	}
	turns, err := s.Store.ListTurns(ctx, sess.ID)
	if err != nil {
		return fail(err)
	}
	var parts []string
	for _, t := range turns {
		if t.Quarantined {
			continue
		}
		entries, err := t.Entries(ctx, bodies{s})
		if err != nil {
			return fail(err)
		}
		parts = append(parts, store.TurnText(entries))
	}
	res, err := s.Summarizer.Summarize(ctx, clip(strings.Join(parts, "\n\n"), s.cfg.SummarizerMaxInput))
	if err != nil {
		return fail(err)
	}
	if err := s.Store.AddSummarizerTokens(ctx, now, res.Tokens); err != nil {
		return true, err
	}
	if err := s.Store.FinishSummary(ctx, sess.ID, res.Text, res.Model); err != nil {
		return true, err
	}
	s.Metrics.summaries.WithLabelValues("ok").Inc()
	return true, nil
}

// clip keeps the start and the end of a text longer than max bytes, where
// a session states its goal and its outcome.
func clip(text string, max int) string {
	if max <= 0 || len(text) <= max {
		return text
	}
	const gap = "\n[…]\n"
	head, tail := (max-len(gap))/2, (max-len(gap))/2
	for head > 0 && !utf8.RuneStart(text[head]) {
		head--
	}
	start := len(text) - tail
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	return text[:head] + gap + text[start:]
}

// deleteObjects deletes queued objects and takes them off the queue; a
// failure stays queued for a later attempt with backoff.
func (s *Server) deleteObjects(ctx context.Context, keys []string) {
	for _, key := range keys {
		referenced, err := s.Store.ObjectReferenced(ctx, key)
		if err != nil {
			s.Log.Warn("object deletion", "key", key, "err", err)
			continue
		}
		if !referenced {
			if s.Objects == nil {
				continue
			}
			if err := s.Objects.Delete(ctx, key); err != nil {
				s.Metrics.objectDeletions.WithLabelValues("error").Inc()
				if ferr := s.Store.ObjectDeletionFailed(ctx, key, err); ferr != nil {
					s.Log.Warn("object deletion", "key", key, "err", ferr)
				}
				continue
			}
		}
		if err := s.Store.ObjectDeleted(ctx, key); err != nil {
			s.Log.Warn("object deletion", "key", key, "err", err)
			continue
		}
		s.Metrics.objectDeletions.WithLabelValues("ok").Inc()
	}
}

// maintainMemory applies memory retention and works through the queue of
// object deletions.
func (s *Server) maintainMemory(ctx context.Context, now time.Time) []error {
	var errs []error
	if n, err := s.Store.DeleteExpiredTurns(ctx, now.Add(-s.cfg.TurnRetention)); err != nil {
		errs = append(errs, err)
	} else {
		s.Metrics.memoryExpired.WithLabelValues("turn").Add(float64(n))
	}
	if n, err := s.Store.DeleteExpiredSummaries(ctx, now.Add(-s.cfg.SummaryRetention)); err != nil {
		errs = append(errs, err)
	} else {
		s.Metrics.memoryExpired.WithLabelValues("summary").Add(float64(n))
	}
	if err := s.Store.PruneMemory(ctx, s.cfg.AccessLogRetention, s.cfg.TurnRetention); err != nil {
		errs = append(errs, err)
	}
	if s.Objects != nil {
		keys, err := s.Store.DueObjectDeletions(ctx, objectBatch)
		if err != nil {
			errs = append(errs, err)
		}
		s.deleteObjects(ctx, keys)
	}
	return errs
}
