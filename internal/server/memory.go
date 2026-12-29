package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
	"github.com/Agent-Barcamp/agent-barcamp/internal/transcript"
)

// Limits of session memory.
const (
	// maxPin is the longest a session can be pinned.
	maxPin = 2 * 365 * 24 * time.Hour
	// maxEntries limits the entries of one turn.
	maxEntries = 10_000
	// abandonedUpload is when an object written for an upload whose row
	// never committed is deleted.
	abandonedUpload = time.Hour
	// searchPage and searchScan are the defaults of Server.searchPage and
	// Server.searchScan.
	searchPage = 100
	searchScan = 1000
)

func (s *Server) memoryRoutes(authed func(string, func(http.ResponseWriter, *http.Request, auth.Identity))) {
	authed("PUT /api/v1/sessions/{id}/turns/{turn_seq}", s.handleUploadTurn)
	authed("DELETE /api/v1/sessions/{id}/turns/{turn_seq}", s.handleDeleteTurn)
	authed("POST /api/v1/sessions/{id}/turns/{turn_seq}/release", s.handleReleaseTurn)
	authed("GET /api/v1/sessions/{id}/turns", s.handleListTurns)
	authed("DELETE /api/v1/sessions/{id}/transcript", s.handleDeleteTranscript)
	authed("GET /api/v1/sessions/{id}/summary", s.handleGetSummary)
	authed("PUT /api/v1/sessions/{id}/pin", s.handlePin)
	authed("GET /api/v1/sessions/{id}/pin", s.handleGetPin)
	authed("DELETE /api/v1/sessions/{id}/pin", s.handleUnpin)
	authed("GET /api/v1/search", s.handleSearch)
	authed("GET /api/v1/me/access-log", s.handleAccessLog)
	authed("POST /api/v1/me/purge", s.handleMyPurge)
	authed("POST /api/v1/admin/purge", s.handleAdminPurge)
}

// bodies saves turn bodies of at least the threshold to object storage.
type bodies struct{ s *Server }

func (b bodies) Save(ctx context.Context, month time.Time, sessionID string, turnSeq int64, data []byte) (string, error) {
	if b.s.Objects == nil || len(data) < b.s.cfg.S3Threshold {
		return "", nil
	}
	r := make([]byte, 8)
	_, _ = rand.Read(r)
	key := fmt.Sprintf("%s/%s/%d-%s.json", month.UTC().Format("2006-01"), sessionID, turnSeq, hex.EncodeToString(r))
	// Queued first, so that the object is deleted if its row never commits.
	if err := b.s.Store.ScheduleObjectDeletion(ctx, key, time.Now().Add(abandonedUpload)); err != nil {
		return "", err
	}
	return key, b.s.Objects.Put(ctx, key, data)
}

func (b bodies) Load(ctx context.Context, key string) ([]byte, error) {
	if b.s.Objects == nil {
		return nil, errors.New("turn body is in object storage, which is not configured")
	}
	return b.s.Objects.Get(ctx, key)
}

// turnSeq parses the turn_seq path value; it answers the request itself
// when it returns false.
func turnSeq(w http.ResponseWriter, r *http.Request) (int64, bool) {
	n, err := strconv.ParseInt(r.PathValue("turn_seq"), 10, 64)
	if err != nil || n < 1 {
		writeError(w, http.StatusNotFound, "not_found", "turn_seq must be a positive integer")
		return 0, false
	}
	return n, true
}

// session loads a session; it answers the request itself when it returns
// false.
func (s *Server) session(w http.ResponseWriter, r *http.Request, sessionID string) (store.Session, bool) {
	if !validID(sessionID) {
		writeError(w, http.StatusNotFound, "not_found", "no such session")
		return store.Session{}, false
	}
	sess, err := s.Store.GetSession(r.Context(), sessionID)
	if err != nil {
		s.fail(w, r, err)
		return store.Session{}, false
	}
	return sess, true
}

// ownOrAdminSession loads a session the caller owns (see owns) or, as an
// administrator, may delete from and pin.
func (s *Server) ownOrAdminSession(w http.ResponseWriter, r *http.Request, id auth.Identity) (store.Session, bool) {
	return s.ownedSession(w, r, id, true)
}

// ownedSession loads a session the caller owns, or with admin also one an
// administrator acts on.
func (s *Server) ownedSession(w http.ResponseWriter, r *http.Request, id auth.Identity, admin bool) (store.Session, bool) {
	sess, ok := s.session(w, r, r.PathValue("id"))
	if !ok {
		return sess, false
	}
	if !id.Owns(sess.Owner.Person) && !(admin && s.isAdmin(id)) {
		writeError(w, http.StatusForbidden, "forbidden", "only the owner or an administrator may do this")
		return sess, false
	}
	return sess, true
}

// readableSession loads a session whose metadata the caller may read;
// others are answered as not found.
func (s *Server) readableSession(w http.ResponseWriter, r *http.Request, rd *reader) (store.Session, bool) {
	sess, ok := s.session(w, r, r.PathValue("id"))
	if !ok {
		return sess, false
	}
	readable, err := rd.session(sess)
	if err != nil {
		s.fail(w, r, err)
		return sess, false
	}
	if !readable {
		writeError(w, http.StatusNotFound, "not_found", "no such session")
		return sess, false
	}
	return sess, true
}

func (s *Server) handleUploadTurn(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	sess, ok := s.ownSession(w, r, id, r.PathValue("id"))
	if !ok {
		return
	}
	seq, ok := turnSeq(w, r)
	if !ok {
		return
	}
	var req api.UploadTurnRequest
	if !decodeLimit(w, r, &req, int64(s.cfg.MaxTurnSize)) {
		return
	}
	if req.TurnSeq != 0 && req.TurnSeq != seq {
		writeError(w, http.StatusBadRequest, "bad_request", "turn_seq in the body differs from the path")
		return
	}
	if len(req.Entries) == 0 || len(req.Entries) > maxEntries {
		writeError(w, http.StatusBadRequest, "bad_request", "a turn has 1 to 10000 entries")
		return
	}
	keys := map[string]bool{}
	for _, e := range req.Entries {
		if e.Key == "" || len(e.Key) > 200 || keys[e.Key] {
			writeError(w, http.StatusBadRequest, "bad_request", "every entry needs a unique key of at most 200 characters")
			return
		}
		keys[e.Key] = true
	}
	prefs, err := s.Store.GetPreferences(r.Context(), sess.Owner.Person)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !prefs.Memory {
		writeError(w, http.StatusConflict, "memory_off", "the person turned memory off (preferences): no turn of theirs is stored")
		return
	}
	if err := s.redactUpload(r.Context(), req.Entries); err != nil {
		s.fail(w, r, err)
		return
	}
	repos, ok := uploadRepos(w, req.Repos)
	if !ok {
		return
	}
	_, changed, err := s.Store.UpsertTurn(r.Context(), store.TurnUpload{
		SessionID: sess.ID, TurnSeq: seq, Entries: req.Entries, Repos: repos, Scan: s.Scanner != nil,
	}, bodies{s})
	if errors.Is(err, store.ErrSessionPrivate) {
		writeError(w, http.StatusConflict, "session_private", "the session is private; its turns are not stored")
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if changed {
		s.Metrics.turnsUploaded.Inc()
		if s.Scanner != nil {
			select {
			case s.scanWake <- struct{}{}:
			default:
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDeleteTurn(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	sess, ok := s.ownOrAdminSession(w, r, id)
	if !ok {
		return
	}
	seq, ok := turnSeq(w, r)
	if !ok {
		return
	}
	s.deleteTurns(w, r, store.TurnFilter{SessionID: sess.ID, TurnSeq: seq}, id)
}

func (s *Server) handleDeleteTranscript(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	sess, ok := s.ownOrAdminSession(w, r, id)
	if !ok {
		return
	}
	if err := s.Store.ForgetPastResponsibilities(r.Context(), sess.ID, "", nil, nil); err != nil {
		s.fail(w, r, err)
		return
	}
	s.deleteTurns(w, r, store.TurnFilter{SessionID: sess.ID}, id)
}

func (s *Server) deleteTurns(w http.ResponseWriter, r *http.Request, f store.TurnFilter, id auth.Identity) {
	d, err := s.Store.DeleteTurns(r.Context(), f, id.Person)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.deletedTurns(r.Context(), d)
	w.WriteHeader(http.StatusNoContent)
}

// deletedTurns counts a committed deletion and deletes its objects at once;
// the maintenance job retries what fails.
func (s *Server) deletedTurns(ctx context.Context, d store.Deleted) {
	s.Metrics.turnsDeleted.Add(float64(d.Turns))
	s.deleteObjects(context.WithoutCancel(ctx), d.Keys)
}

func (s *Server) handleReleaseTurn(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	sess, ok := s.ownedSession(w, r, id, false)
	if !ok {
		return
	}
	seq, ok := turnSeq(w, r)
	if !ok {
		return
	}
	err := s.Store.ReleaseTurn(r.Context(), sess.ID, seq)
	if errors.Is(err, store.ErrNotQuarantined) {
		writeError(w, http.StatusConflict, "not_quarantined", "the turn is not quarantined")
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// maxTurnRepos limits the repositories of one turn.
const maxTurnRepos = 100

// uploadRepos checks the repositories of a turn upload and trims their
// slashes; nil stays nil. It answers the request itself when it returns
// false.
func uploadRepos(w http.ResponseWriter, repos []string) ([]string, bool) {
	if repos == nil {
		return nil, true
	}
	if len(repos) > maxTurnRepos {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("a turn names at most %d repositories", maxTurnRepos))
		return nil, false
	}
	out := make([]string, len(repos))
	for i, repo := range repos {
		out[i] = strings.Trim(strings.TrimSpace(repo), "/")
		if out[i] == "" || len(out[i]) > 500 {
			writeError(w, http.StatusBadRequest, "bad_request", "every repository is a path of 1 to 500 characters")
			return nil, false
		}
	}
	return out, true
}

// pinUntil returns when a session's memory expires at the earliest: at
// created plus retention, or at the end of its pin.
func pinUntil(created time.Time, retention time.Duration, pin *api.Pin) time.Time {
	exp := created.Add(retention)
	if pin != nil && pin.Until.After(exp) {
		return pin.Until
	}
	return exp
}

func (s *Server) pinOf(ctx context.Context, sessionID string) (*api.Pin, error) {
	p, err := s.Store.GetPin(ctx, sessionID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return &p, err
}

// turnPage selects the turns of one GET .../turns: from a turn sequence
// number or from the turn running at a time, at most limit turns (0: all).
type turnPage struct {
	from  int64
	at    *time.Time
	limit int
}

// queryTurnPage parses from, at and limit; it answers the request itself
// when it returns false.
func queryTurnPage(w http.ResponseWriter, r *http.Request) (turnPage, bool) {
	p := turnPage{from: 1}
	if v := r.URL.Query().Get("from"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "bad_request", "from must be a positive turn_seq")
			return p, false
		}
		p.from = n
	}
	var ok bool
	if p.at, ok = queryTime(w, r, "at"); !ok {
		return p, false
	}
	if p.at != nil && r.URL.Query().Has("from") {
		writeError(w, http.StatusBadRequest, "bad_request", "set at most one of from and at")
		return p, false
	}
	p.limit, ok = queryLimit(w, r, 0, maxEntries)
	return p, ok
}

// handleListTurns lists the turns of a session that the caller may read,
// each by its own repositories.
func (s *Server) handleListTurns(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	rd := s.reader(r.Context(), id)
	sess, ok := s.readableSession(w, r, rd)
	if !ok {
		return
	}
	page, ok := queryTurnPage(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	stored, err := s.Store.ListTurns(ctx, sess.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	pin, err := s.pinOf(ctx, sess.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	owner := id.Owns(sess.Owner.Person)
	repos := []string{}
	for _, t := range stored {
		repos = append(repos, t.Repos...)
	}
	if err := rd.prefetch(repos); err != nil {
		s.fail(w, r, err)
		return
	}
	out := []api.Turn{}
	for _, t := range stored {
		if (t.Quarantined && !owner) || t.TurnSeq < page.from {
			continue
		}
		readable, err := rd.transcript(sess.Owner.Person, t.Repos, false)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if !readable {
			continue
		}
		if page.limit > 0 && len(out) == page.limit {
			break
		}
		entries, err := t.Entries(ctx, bodies{s})
		if err != nil {
			s.fail(w, r, err)
			return
		}
		turn := t.Turn
		turn.Owner.DisplayName = sess.Owner.DisplayName
		turn.Entries = entries
		turn.ExpiresAt = pinUntil(t.CreatedAt, s.cfg.TurnRetention, pin)
		if page.at != nil && len(out) == 0 && !turn.Covers(*page.at) {
			continue
		}
		if id.Service.OnlyProse() {
			turn.Entries = transcript.Prose(entries)
		}
		out = append(out, turn)
	}
	if !owner && len(out) > 0 {
		if !s.logAccess(w, r, id, "turns", map[string]string{sess.ID: sess.Owner.Person}) {
			return
		}
	}
	s.noteSearchOpen(ctx, id, r.URL.Query().Get("chunk"), sess.ID)
	writeJSON(w, http.StatusOK, out)
}

// logAccess records a transcript read before its content is sent; it
// answers the request itself when it returns false, so that nothing is
// read unlogged.
func (s *Server) logAccess(w http.ResponseWriter, r *http.Request, id auth.Identity, via string, owners map[string]string) bool {
	if err := s.Store.LogAccess(r.Context(), api.Principal{Person: id.Person, DisplayName: id.DisplayName}, via, owners); err != nil {
		s.fail(w, r, err)
		return false
	}
	return true
}

// handleGetSummary returns a session's summary to those who may read every
// turn it was made from.
func (s *Server) handleGetSummary(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	rd := s.reader(r.Context(), id)
	sess, ok := s.readableSession(w, r, rd)
	if !ok {
		return
	}
	sum, err := s.Store.GetSummary(r.Context(), sess.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	readable, err := rd.transcript(sess.Owner.Person, sum.Repos, sum.Unscoped)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !readable {
		writeError(w, http.StatusNotFound, "not_found", "no such summary")
		return
	}
	pin, err := s.pinOf(r.Context(), sess.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	sum.ExpiresAt = pinUntil(sum.CreatedAt, s.cfg.SummaryRetention, pin)
	if !id.Owns(sess.Owner.Person) && !s.logAccess(w, r, id, "summary", map[string]string{sess.ID: sess.Owner.Person}) {
		return
	}
	writeJSON(w, http.StatusOK, sum.Summary)
}

func (s *Server) handlePin(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	sess, ok := s.ownOrAdminSession(w, r, id)
	if !ok {
		return
	}
	var req api.PinRequest
	if !decode(w, r, &req) {
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Reason == "" || len(req.Reason) > 500 {
		writeError(w, http.StatusBadRequest, "bad_request", "a pin needs a reason of at most 500 characters")
		return
	}
	now := time.Now()
	until := now.Add(maxPin)
	if req.Until != nil {
		if !req.Until.After(now) || req.Until.After(until.Add(time.Minute)) {
			writeError(w, http.StatusBadRequest, "bad_request", "until must be in the future and at most two years ahead")
			return
		}
		until = *req.Until
	}
	pin, err := s.Store.SetPin(r.Context(), sess.ID, req.Reason, id.Person, until)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, pin)
}

func (s *Server) handleGetPin(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	sess, ok := s.readableSession(w, r, s.reader(r.Context(), id))
	if !ok {
		return
	}
	pin, err := s.Store.GetPin(r.Context(), sess.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, pin)
}

func (s *Server) handleUnpin(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	sess, ok := s.ownOrAdminSession(w, r, id)
	if !ok {
		return
	}
	if err := s.Store.DeletePin(r.Context(), sess.ID); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// queryTime parses an optional RFC 3339 query parameter.
func queryTime(w http.ResponseWriter, r *http.Request, name string) (*time.Time, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return nil, true
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", name+" must be an RFC 3339 time")
		return nil, false
	}
	return &t, true
}

// queryLimit parses the limit query parameter.
func queryLimit(w http.ResponseWriter, r *http.Request, def, max int) (int, bool) {
	v := r.URL.Query().Get("limit")
	if v == "" {
		return def, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > max {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("limit must be between 1 and %d", max))
		return 0, false
	}
	return n, true
}

func (s *Server) handleAccessLog(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	before, ok := queryTime(w, r, "before")
	if !ok {
		return
	}
	limit, ok := queryLimit(w, r, 50, 200)
	if !ok {
		return
	}
	var b time.Time
	if before != nil {
		b = *before
	}
	entries, err := s.Store.AccessLog(r.Context(), id.Person, b, limit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if entries == nil {
		entries = []api.AccessLogEntry{}
	}
	writeJSON(w, http.StatusOK, entries)
}

func (s *Server) handleMyPurge(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	var req api.PurgeRequest
	if !decode(w, r, &req) {
		return
	}
	if req.Person != "" && !id.Owns(req.Person) {
		writeError(w, http.StatusForbidden, "forbidden", "you purge only your own items")
		return
	}
	if req.SessionID == "" && req.Person == "" {
		req.Person = id.Person
	}
	s.purge(w, r, id, req, false)
}

func (s *Server) handleAdminPurge(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	if !s.isAdmin(id) {
		writeError(w, http.StatusForbidden, "forbidden", "only administrators purge")
		return
	}
	var req api.PurgeRequest
	if !decode(w, r, &req) {
		return
	}
	s.purge(w, r, id, req, true)
}

// purge deletes a session's turns, summary and messages, or a person's
// turns, summaries and messages created in a time range.
func (s *Server) purge(w http.ResponseWriter, r *http.Request, id auth.Identity, req api.PurgeRequest, admin bool) {
	if (req.SessionID == "") == (req.Person == "") {
		writeError(w, http.StatusBadRequest, "bad_request", "set exactly one of session_id and person")
		return
	}
	if req.Since != nil && req.Until != nil && !req.Since.Before(*req.Until) {
		writeError(w, http.StatusBadRequest, "bad_request", "since must be before until")
		return
	}
	ctx := r.Context()
	var (
		out api.PurgeResponse
		f   store.TurnFilter
	)
	if req.SessionID != "" {
		if req.Since != nil || req.Until != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "a session purge takes no time range")
			return
		}
		sess, ok := s.session(w, r, req.SessionID)
		if !ok {
			return
		}
		if !admin && !id.Owns(sess.Owner.Person) {
			writeError(w, http.StatusForbidden, "forbidden", "not your session")
			return
		}
		f = store.TurnFilter{SessionID: sess.ID}
	} else {
		f = store.TurnFilter{Person: req.Person, Since: req.Since, Until: req.Until}
	}
	err := s.Store.PurgeResponsibilities(ctx, req.SessionID, req.Person, req.Since, req.Until)
	// after it, as what it deleted became history
	if err == nil {
		err = s.Store.ForgetPastResponsibilities(ctx, req.SessionID, req.Person, req.Since, req.Until)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	d, err := s.Store.DeleteTurns(ctx, f, id.Person)
	if err == nil {
		err = s.Store.DeleteSearchLog(ctx, req.SessionID, req.Person, req.Since, req.Until)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.deletedTurns(ctx, d)
	out.Turns, out.Summaries = d.Turns, d.Summaries
	if req.Person != "" {
		n, err := s.Store.DeleteSummaries(ctx, req.Person, req.Since, req.Until)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		out.Summaries += n
	}
	ids, err := s.Store.MessageIDs(ctx, req.SessionID, req.Person, req.Since, req.Until)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for _, msgID := range ids {
		err := s.Store.DeleteMessage(ctx, msgID, id.Person)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			s.fail(w, r, err)
			return
		}
		out.Messages++
		s.Metrics.messagesDeleted.Inc()
	}
	if out.Messages > 0 {
		s.wakeRetraction()
	}
	writeJSON(w, http.StatusOK, out)
}
