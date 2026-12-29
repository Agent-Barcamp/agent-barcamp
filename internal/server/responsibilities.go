package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/providers"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
	"github.com/Agent-Barcamp/agent-barcamp/internal/transcript"
)

// Timing and limits of responsibilities.
const (
	// defaultMaxTerm ends a responsibility when none is configured.
	defaultMaxTerm = 30 * 24 * time.Hour
	// touchTerm is how long a touched path or branch stays a session's.
	touchTerm = time.Hour
	// activeEdit is how recently a derived responsibility was recorded for
	// its session to be at it now.
	activeEdit = 15 * time.Minute
	// recentActivity is how long a session counts as at it in the last hour.
	recentActivity = time.Hour
	// subjectChecks is how many subjects one maintenance run asks about.
	subjectChecks = 100
	// scopePage is the default of Server.scopePage.
	scopePage = 50
	// candidateSessions bounds the past holders one history reads before the
	// permission rule.
	candidateSessions = 500
	// pinCandidates bounds the pins one touch reads before the permission
	// rule.
	pinCandidates = 100
)

// subjects are the subject providers that the access and task providers
// offer.
func subjects(access providers.AccessProvider, tasks providers.TaskProvider) map[api.ScopeKind]providers.SubjectProvider {
	out := map[api.ScopeKind]providers.SubjectProvider{}
	if p := providers.TicketSubjects(tasks); tasks != nil && p != nil {
		out[api.ScopeTicket] = p
	}
	if g, ok := access.(*providers.GitLab); ok {
		out[api.ScopeMergeRequest], out[api.ScopeBranch] = g.MergeRequests(), g.Branches()
	}
	return out
}

func (s *Server) registerResponsibilityRoutes(authed func(string, func(http.ResponseWriter, *http.Request, auth.Identity))) {
	authed("POST /api/v1/sessions/{id}/responsibilities", s.handleDeclare)
	authed("GET /api/v1/sessions/{id}/responsibilities", s.handleSessionResponsibilities)
	authed("DELETE /api/v1/sessions/{id}/responsibilities/{rid}", s.handleRelease)
	authed("POST /api/v1/sessions/{id}/touch", s.handleTouch)
	authed("GET /api/v1/responsibilities", s.handleLookup)
	authed("GET /api/v1/responsibilities/overview", s.handleOverview)
}

func (c *Config) scopeKinds() []api.ScopeKind {
	var out []api.ScopeKind
	for k := range strings.SplitSeq(c.ScopeKinds, ",") {
		if k = strings.TrimSpace(k); k != "" {
			out = append(out, api.ScopeKind(k))
		}
	}
	return out
}

// refusal is why the server does not take a scope.
type refusal struct {
	status       int
	code, reason string
}

// checkScope returns the scope normalised, or why the server does not take
// it.
func (s *Server) checkScope(sc api.Scope) (api.Scope, *refusal) {
	out, err := sc.Normalize()
	// one spelling: a key that is one only in capitals is written so
	if err == nil && out.Kind == api.ScopeTicket && !providers.ValidKey(s.Tasks, out.Key) &&
		providers.ValidKey(s.Tasks, strings.ToUpper(out.Key)) {
		out.Key = strings.ToUpper(out.Key)
	}
	if err != nil {
		return sc, &refusal{http.StatusBadRequest, "bad_request", "scope: " + err.Error()}
	}
	if kinds := s.cfg.scopeKinds(); len(kinds) > 0 && !slices.Contains(kinds, out.Kind) {
		return sc, &refusal{http.StatusBadRequest, "scope_kind", "this server takes no " + string(out.Kind) + " scopes"}
	}
	if out.Kind == api.ScopeTicket && !providers.ValidKey(s.Tasks, out.Key) {
		return sc, &refusal{http.StatusBadRequest, "bad_request", "scope: ticket keys match " + s.Tasks.KeyPattern().String()}
	}
	return out, nil
}

// scope is checkScope for one scope of a request. It answers the request
// itself when it returns false.
func (s *Server) scope(w http.ResponseWriter, sc api.Scope) (api.Scope, bool) {
	out, no := s.checkScope(sc)
	if no != nil {
		writeError(w, no.status, no.code, no.reason)
	}
	return out, no == nil
}

// scopeCount reports whether a request names between one and api.MaxScopes
// scopes. It answers the request itself when it returns false.
func scopeCount(w http.ResponseWriter, scopes []api.Scope) bool {
	if len(scopes) == 0 || len(scopes) > api.MaxScopes {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("name 1 to %d scopes", api.MaxScopes))
		return false
	}
	return true
}

// mayTake returns why a session may not hold, or post about, a scope: a
// repository its person does not read, or a ticket whose task room they may
// not join. ctx bounds the question to the task provider, whose failure
// refuses nobody. suggest has the refusal name what the scope may misspell,
// for a caller who reads it.
func (s *Server) mayTake(ctx context.Context, rd *reader, sess store.Session, sc api.Scope, suggest bool) (*refusal, error) {
	switch {
	case sc.Kind.InRepo():
		ok, err := rd.repo(sc.Repo)
		if err != nil || ok {
			return nil, err
		}
		if !suggest {
			return unreadable(), nil
		}
		return s.forbiddenRepo(rd, sess.Repo, sc.Repo)
	case sc.Kind == api.ScopeTicket:
		task, err := s.Tasks.Lookup(ctx, sc.Key)
		if err != nil {
			s.Log.Warn("ticket lookup failed", "err", err)
		} else if !task.Exists {
			if !suggest {
				return unknown(sc.Kind), nil
			}
			return s.unknownSubject(ctx, rd, sc)
		}
		ok, err := rd.ticket(sc.Key, sess.Repo)
		if err != nil || ok {
			return nil, err
		}
		return unreadableTicket(), nil
	}
	return nil, nil
}

// ticket applies the task room rule to a ticket: the readers of a
// repository linked to its room, or of linked, and the operators.
func (rd *reader) ticket(key, linked string) (bool, error) {
	if rd.s.isOperator(rd.id) {
		return true, nil
	}
	if svc := rd.id.Service; svc != nil {
		return svc.Allows(api.RoomTask, key), nil
	}
	if ok, err := rd.repo(linked); ok || err != nil {
		return ok, err
	}
	room, err := rd.s.Store.RoomByKey(rd.ctx, api.RoomTask, key)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return rd.room(room)
}

// responsibility reports whether the caller may see a responsibility: their
// own, and others by the rule of their scope's kind.
func (rd *reader) responsibility(r store.Responsibility) (bool, error) {
	switch {
	case rd.id.Owns(r.Session.Owner.Person):
		return true, nil
	case r.Scope.Kind.InRepo():
		return rd.repo(r.Scope.Repo)
	case r.Scope.Kind == api.ScopeTicket:
		return rd.ticket(r.Scope.Key, r.LinkedRepo)
	}
	return rd.session(r.Session)
}

// visible keeps the responsibilities the caller may see.
func (rd *reader) visible(list []store.Responsibility) ([]store.Responsibility, error) {
	var out []store.Responsibility
	for _, r := range list {
		ok, err := rd.responsibility(r)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, r)
		}
	}
	return out, nil
}

// activity says how recently a responsibility's session was at it.
func activity(r store.Responsibility, now time.Time) api.ScopeActivity {
	online := r.Session.EndedAt == nil && now.Sub(r.Session.LastSeen) < offlineAfter
	// what a session says or shows it is at, it is at while it is there
	lasting := r.Origin == api.OriginDeclared || r.Standing
	switch {
	case online && (lasting || now.Sub(r.UpdatedAt) < activeEdit):
		return api.ActiveNow
	case now.Sub(r.UpdatedAt) < recentActivity:
		return api.ActiveRecent
	case lasting && now.Sub(r.Session.LastSeen) < recentActivity:
		return api.ActiveRecent
	}
	return ""
}

// holder is a responsibility's session as others see it.
func holder(s store.Session) api.Principal {
	attrs := api.ReaderAttributes(s.Attributes)
	return api.Principal{
		Person: s.Owner.Person, DisplayName: s.Owner.DisplayName, SessionID: s.ID, SessionHandle: s.SessionHandle,
		SessionName: api.SessionName(attrs, s.ID), Ticket: api.Ticket(attrs),
	}
}

// awaySince is since when a session is away, and nil for one that is not.
func awaySince(s store.Session) *time.Time {
	if readState(s.State, s.LastSeen) != api.StateAway {
		return nil
	}
	return &s.LastSeen
}

func apiResponsibility(r store.Responsibility, now time.Time) api.Responsibility {
	out := r.Responsibility
	out.Holder, out.Activity = holder(r.Session), activity(r, now)
	out.Stopped, out.AwaySince = r.Session.EndedAt != nil, awaySince(r.Session)
	return out
}

// ranked renders responsibilities in lookup order: claims, oldest first,
// then those at it now, then in the last hour, then the rest, and last the
// standing ones of a whole repository, which every session in it has.
func ranked(list []store.Responsibility) []api.Responsibility {
	now := time.Now()
	out := make([]api.Responsibility, len(list))
	everyone := map[string]bool{}
	for i, r := range list {
		out[i] = apiResponsibility(r, now)
		everyone[r.ID] = r.Standing && r.Scope.Kind == api.ScopeRepo
	}
	rank := func(r api.Responsibility) int {
		switch {
		case everyone[r.ID]:
			return 4
		case r.Kind == api.Claims:
			return 0
		case r.Activity == api.ActiveNow:
			return 1
		case r.Activity == api.ActiveRecent:
			return 2
		}
		return 3
	}
	slices.SortStableFunc(out, func(a, b api.Responsibility) int {
		if d := cmp.Compare(rank(a), rank(b)); d != 0 {
			return d
		}
		if a.Kind == api.Claims {
			return a.CreatedAt.Compare(b.CreatedAt)
		}
		return b.UpdatedAt.Compare(a.UpdatedAt)
	})
	return out
}

// activeSession loads a session of the caller that has not ended. It answers
// the request itself when it returns false.
func (s *Server) activeSession(w http.ResponseWriter, r *http.Request, id auth.Identity) (store.Session, bool) {
	sess, ok := s.ownSession(w, r, id, r.PathValue("id"))
	if ok && sess.State == api.StateEnded {
		writeError(w, http.StatusConflict, "session_ended", "session has ended")
		ok = false
	}
	return sess, ok
}

// subjectState asks the provider of a scope's kind, and reports whether
// there is one.
func (s *Server) subjectState(ctx context.Context, sc api.Scope) (providers.SubjectState, bool, error) {
	p := s.Subjects[sc.Kind]
	if p == nil {
		return providers.SubjectState{}, false, nil
	}
	state, err := p.Subject(ctx, sc.Repo, sc.Key)
	return state, true, err
}

func (s *Server) maxTerm() time.Duration { return cmp.Or(s.cfg.ResponsibilityMaxTerm, defaultMaxTerm) }

func (s *Server) touchTerm() time.Duration { return min(touchTerm, s.maxTerm()) }

// term applies a declared term to a responsibility. It answers the request
// itself when it returns false.
func (s *Server) term(w http.ResponseWriter, r *http.Request, t api.Term, n *store.NewResponsibility) bool {
	set := 0
	for _, is := range []bool{t.Until != nil, t.DurationSeconds != 0, t.WhileSession, t.UntilSubjectEnds} {
		if is {
			set++
		}
	}
	now := time.Now()
	latest := now.Add(s.maxTerm())
	n.ExpiresAt = latest
	switch {
	case set > 1:
		writeError(w, http.StatusBadRequest, "bad_request", "set at most one of until, duration_seconds, while_session and until_subject_ends")
		return false
	case t.DurationSeconds < 0 || t.Until != nil && !t.Until.After(now):
		writeError(w, http.StatusBadRequest, "bad_request", "the term must end in the future")
		return false
	case t.Until != nil && t.Until.Before(latest):
		n.ExpiresAt = *t.Until
	case t.DurationSeconds > 0 && t.DurationSeconds < int64(s.maxTerm()/time.Second):
		n.ExpiresAt = now.Add(time.Duration(t.DurationSeconds) * time.Second)
	case t.UntilSubjectEnds:
		state, known, err := s.subjectState(r.Context(), n.Scope)
		switch {
		case !known:
			writeError(w, http.StatusBadRequest, "no_subject", "the server cannot tell when a "+string(n.Scope.Kind)+
				" ends: give a time (until, duration_seconds) or while_session")
		case err != nil:
			s.Log.Warn("subject lookup failed", "kind", n.Scope.Kind, "err", err)
			writeError(w, http.StatusBadGateway, "provider_failed", "the provider did not answer: retry, or give a time or while_session")
		case state.Ended && state.Exists:
			writeError(w, http.StatusConflict, "subject_ended", "the "+string(n.Scope.Kind)+" has ended already")
		case !state.Exists:
			writeError(w, http.StatusNotFound, "not_found", "the provider does not know this "+string(n.Scope.Kind))
		default:
			n.UntilSubject = true
			return true
		}
		return false
	case t.Until == nil && t.DurationSeconds == 0:
		n.WhileSession = true
	}
	return true
}

func (s *Server) handleDeclare(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	sess, ok := s.activeSession(w, r, id)
	if !ok {
		return
	}
	var req api.DeclareRequest
	if !decode(w, r, &req) || !scopeCount(w, req.Scopes) {
		return
	}
	switch req.Kind {
	case api.Claims, api.WorkingOn, api.Reviewing, api.WaitingOn:
	default:
		writeError(w, http.StatusBadRequest, "bad_request", "kind must be claims, working_on, reviewing or waiting_on")
		return
	}
	ctx := r.Context()
	if off, err := s.chatOff(ctx, id.Person); err != nil {
		s.fail(w, r, err)
		return
	} else if off {
		writeError(w, http.StatusConflict, "chat_off", chatOffReason)
		return
	}
	rd := s.reader(ctx, id)
	rctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	var list []store.NewResponsibility
	var scopes []api.Scope
	for _, sc := range req.Scopes {
		if sc, ok = s.scope(w, sc); !ok {
			return
		}
		no, err := s.mayTake(rctx, rd, sess, sc, true)
		if err == nil && no == nil {
			sc, _, no, err = s.resolveScope(rctx, rd, sc, resolving{linked: sess.Repo})
		}
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if no != nil {
			writeError(w, no.status, no.code, no.reason)
			return
		}
		// two spellings of one thing are one
		if slices.Contains(scopes, sc) {
			continue
		}
		n := store.NewResponsibility{Scope: sc, Kind: req.Kind, Origin: api.OriginDeclared, LinkedRepo: sess.Repo}
		if !s.term(w, r, req.Term, &n) {
			return
		}
		list, scopes = append(list, n), append(scopes, sc)
	}
	ids, err := s.Store.SaveResponsibilities(ctx, sess.ID, list)
	if errors.Is(err, store.ErrResponsibilityLimit) {
		writeError(w, http.StatusTooManyRequests, "responsibility_limit",
			"the session holds too many responsibilities; release some first")
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.cameToHold(ctx, sess.ID, scopes)
	all, err := s.Store.ScopedResponsibilities(ctx, scopes)
	if err == nil {
		all, err = rd.visible(all)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var mine, others []store.Responsibility
	for _, x := range all {
		switch {
		case x.Session.ID != sess.ID:
			others = append(others, x)
		case slices.Contains(ids, x.ID):
			mine = append(mine, x)
		}
	}
	overlaps := ranked(others)
	writeJSON(w, http.StatusOK, api.DeclareResponse{Responsibilities: ranked(mine),
		Overlaps: overlaps[:min(len(overlaps), api.MaxScopeClaims)]})
}

func (s *Server) handleSessionResponsibilities(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	sessionID := r.PathValue("id")
	if !validID(sessionID) {
		writeError(w, http.StatusNotFound, "not_found", "no such session")
		return
	}
	ctx := r.Context()
	sess, err := s.Store.GetSession(ctx, sessionID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rd := s.reader(ctx, id)
	list, err := s.Store.SessionResponsibilities(ctx, sess.ID)
	if err == nil {
		list, err = rd.visible(list)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if len(list) == 0 {
		ok, err := rd.session(sess)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if !ok {
			writeError(w, http.StatusNotFound, "not_found", "no such session")
			return
		}
	}
	now := time.Now()
	out := make([]api.Responsibility, len(list))
	for i, x := range list {
		out[i] = apiResponsibility(x, now)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleRelease(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	sess, ok := s.ownSession(w, r, id, r.PathValue("id"))
	if !ok {
		return
	}
	rid := r.PathValue("rid")
	if !validID(rid) {
		writeError(w, http.StatusNotFound, "not_found", "no such responsibility")
		return
	}
	if err := s.Store.ReleaseResponsibility(r.Context(), sess.ID, rid); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// requestedScope reads the scope of a lookup from the kind, repo and key
// parameters. It answers the request itself when it returns false.
func (s *Server) requestedScope(w http.ResponseWriter, r *http.Request) (api.Scope, bool) {
	q := r.URL.Query()
	return s.scope(w, api.Scope{Kind: api.ScopeKind(q.Get("kind")), Repo: q.Get("repo"), Key: q.Get("key")})
}

// lookup returns who is responsible for a scope as far as the caller may
// see, ranked and cut to api.MaxScopeClaims, whether there are more, and the
// stored responsibilities the caller may see.
func (s *Server) lookup(rd *reader, sc api.Scope) (api.ScopeLookup, []store.Responsibility, error) {
	list, err := s.Store.ScopedResponsibilities(rd.ctx, []api.Scope{sc})
	if err == nil {
		list, err = rd.visible(list)
	}
	if err != nil {
		return api.ScopeLookup{}, nil, err
	}
	out := api.ScopeLookup{Responsibilities: ranked(list)}
	if len(out.Responsibilities) > api.MaxScopeClaims {
		out.Responsibilities, out.More = out.Responsibilities[:api.MaxScopeClaims], true
	}
	return out, list, nil
}

// linkedRepo is the repository of the caller's session of this id, "" without
// one.
func (s *Server) linkedRepo(ctx context.Context, id auth.Identity, sessionID string) (string, error) {
	if !validID(sessionID) {
		return "", nil
	}
	sess, err := s.Store.GetSession(ctx, sessionID)
	if errors.Is(err, store.ErrNotFound) || err == nil && !ownsSession(id, sess) {
		return "", nil
	}
	return sess.Repo, err
}

// handleLookup answers who is responsible for a scope. session names the
// caller's session, whose repository reads task rooms; checks says that the
// caller looked for a branch in its checkout, local that it is there: only
// then is a branch that nothing knows refused.
// history asks for the scope's history too, from before on.
func (s *Server) handleLookup(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	sc, ok := s.requestedScope(w, r)
	if !ok {
		return
	}
	ctx, q := r.Context(), r.URL.Query()
	rd := s.reader(ctx, id)
	how := resolving{checks: q.Has("checks"), local: q.Has("local")}
	var err error
	if how.linked, err = s.linkedRepo(ctx, id, q.Get("session")); err != nil {
		s.fail(w, r, err)
		return
	}
	rctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	sc, unverified, no, err := s.resolveScope(rctx, rd, sc, how)
	var out api.ScopeLookup
	if err == nil {
		out, _, err = s.lookup(rd, sc)
	}
	// a repository the caller may not read answers as one that does not
	// exist, unless it shows them something
	if err == nil && no == nil && how.checks && sc.Kind.InRepo() && len(out.Responsibilities) == 0 {
		var readable bool
		if readable, err = rd.repo(sc.Repo); err == nil && !readable {
			no, err = s.forbiddenRepo(rd, how.linked, sc.Repo)
		}
	}
	switch {
	case err != nil:
		s.fail(w, r, err)
	case no != nil:
		writeError(w, no.status, no.code, no.reason)
	default:
		if q.Has("history") {
			before, ok := beforeSeq(w, r)
			if !ok {
				return
			}
			if out.History, err = s.scopeHistory(rd, sc, how.linked, before, nil); err != nil {
				s.fail(w, r, err)
				return
			}
		}
		out.Scope, out.Unverified = &sc, unverified
		writeJSON(w, http.StatusOK, out)
	}
}

// Sizes of a page of the overview.
const (
	overviewRows = 100
	overviewPins = 100
)

// handleOverview answers what the web UI shows of responsibilities: with a
// scope (kind, repo, key) the answer of handleLookup, the pins about it and
// its history from before on, else a page of all the caller may see, by
// scope, with the pins of its scopes and what it can be filtered by.
func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	q := r.URL.Query()
	rd := s.reader(r.Context(), id)
	var (
		out      api.ResponsibilityOverview
		list     []api.Responsibility
		sessions = map[string]store.Session{}
		pins     store.PinScopes
		asked    *api.Scope
	)
	if q.Get("kind") != "" {
		sc, ok := s.requestedScope(w, r)
		if !ok {
			return
		}
		found, stored, err := s.lookup(rd, sc)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		list, out.More = found.Responsibilities, found.More
		for _, x := range stored {
			sessions[x.Session.ID] = x.Session
		}
		pins = store.PinScopes{Scopes: []api.Scope{sc}, Related: true}
		asked = &sc
	} else {
		offset := 0
		if v := q.Get("offset"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				writeError(w, http.StatusBadRequest, "bad_request", "offset must be a number")
				return
			}
			offset = n
		}
		f := store.ResponsibilityFilter{
			Repo: strings.Trim(q.Get("repo"), "/"), ScopeKind: api.ScopeKind(q.Get("scope_kind")),
			Kind: api.ResponsibilityKind(q.Get("holds")), Person: q.Get("person"), SessionID: q.Get("session"),
		}
		var err error
		if f.Access, err = s.readableGroups(rd, &out); err != nil {
			s.fail(w, r, err)
			return
		}
		stored, err := s.Store.ListResponsibilities(r.Context(), f, offset, overviewRows+1)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if len(stored) > overviewRows {
			stored, out.NextOffset = stored[:overviewRows], offset+overviewRows
		}
		now := time.Now()
		for _, x := range stored {
			sessions[x.Session.ID] = x.Session
			list = append(list, apiResponsibility(x, now))
			pins.Scopes = append(pins.Scopes, x.Scope)
		}
	}
	out.Responsibilities = make([]api.ListedResponsibility, len(list))
	for i, x := range list {
		out.Responsibilities[i] = api.ListedResponsibility{Responsibility: x}
		// busy or idle is the session's metadata, for those who may read it
		sess := sessions[x.Holder.SessionID]
		ok, err := rd.session(sess)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if ok {
			out.Responsibilities[i].State = visibleSession(id, sess).State
		}
	}
	if len(pins.Scopes) > 0 {
		if err := s.overviewPins(rd, pins, &out); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	if asked != nil {
		before, ok := beforeSeq(w, r)
		if !ok {
			return
		}
		if err := s.overviewHistory(rd, *asked, q.Get("session"), before, &out); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// readableGroups returns the groups of responsibilities the caller may see,
// and names their repositories and holders in out.
func (s *Server) readableGroups(rd *reader, out *api.ResponsibilityOverview) ([]string, error) {
	groups, err := s.Store.ResponsibilityGroups(rd.ctx)
	if err != nil {
		return nil, err
	}
	// ask for all repositories at once, which prefetch does concurrently
	var repos []string
	for _, g := range groups {
		if g.Scope.Kind.InRepo() && !rd.id.Owns(g.Session.Owner.Person) {
			repos = append(repos, g.Scope.Repo)
		}
	}
	if err := rd.prefetch(repos); err != nil {
		return nil, err
	}
	var access []string
	tickets := map[[2]string]bool{}
	holders := map[string]bool{}
	for _, g := range groups {
		ticket := [2]string{g.Scope.Key, g.LinkedRepo}
		ok, cached := tickets[ticket]
		if g.Scope.Kind != api.ScopeTicket || rd.id.Owns(g.Session.Owner.Person) || !cached {
			if ok, err = rd.responsibility(g.Responsibility); err != nil {
				return nil, err
			}
			if g.Scope.Kind == api.ScopeTicket && !rd.id.Owns(g.Session.Owner.Person) {
				tickets[ticket] = ok
			}
		}
		if !ok {
			continue
		}
		access = append(access, g.Access)
		if g.Scope.Kind.InRepo() {
			out.Repos = append(out.Repos, g.Scope.Repo)
		}
		if p := g.Session.Owner; !holders[p.Person] {
			holders[p.Person] = true
			out.Holders = append(out.Holders, api.Principal{Person: p.Person, DisplayName: p.DisplayName})
		}
	}
	slices.Sort(out.Repos)
	out.Repos = slices.Compact(out.Repos)
	slices.SortFunc(out.Holders, func(a, b api.Principal) int {
		return cmp.Or(strings.Compare(a.DisplayName, b.DisplayName), strings.Compare(a.Person, b.Person))
	})
	return access, nil
}

// readablePinRooms returns the rooms the caller may read with a live pin of
// the selection.
func (s *Server) readablePinRooms(rd *reader, p store.PinScopes) ([]string, error) {
	rooms, err := s.Store.PinRooms(rd.ctx, p)
	if err != nil {
		return nil, err
	}
	var readable []string
	for _, room := range rooms {
		ok, err := rd.room(room)
		if err != nil {
			return nil, err
		}
		if ok {
			readable = append(readable, room.ID)
		}
	}
	return readable, nil
}

// overviewPins adds the live pins of the selection from rooms the caller may
// read. The rooms are checked first, so that pins of others never crowd out
// readable ones.
func (s *Server) overviewPins(rd *reader, p store.PinScopes, out *api.ResponsibilityOverview) error {
	readable, err := s.readablePinRooms(rd, p)
	if err != nil || len(readable) == 0 {
		return err
	}
	pins, err := s.Store.LivePins(rd.ctx, p, readable, overviewPins+1)
	if err != nil {
		return err
	}
	if len(pins) > overviewPins {
		pins, out.MorePins = pins[:overviewPins], true
	}
	for _, pin := range pins {
		out.Pins = append(out.Pins, scopeNotice(pin))
	}
	return nil
}

// scopeNotice is a pinned message as an answer carries it, its body cut.
func scopeNotice(p store.RoomMessage) api.ScopeNotice {
	msg := p.Message.Message
	cutBody(&msg)
	return api.ScopeNotice{Message: msg}
}

// cutBody cuts the body of a message a session is told of unasked to
// api.MaxNoticeBody bytes and marks it truncated.
func cutBody(m *api.Message) {
	if cut, n := transcript.Cut(m.Body, api.MaxNoticeBody); n > 0 {
		m.Body, m.Truncated = cut, true
	}
}

// derived records the touched scopes of a session as working_on.
func (s *Server) derived(ctx context.Context, sess store.Session, sc api.Scope) store.NewResponsibility {
	now := time.Now()
	n := store.NewResponsibility{Scope: sc, Kind: api.WorkingOn, Origin: api.OriginDerived, LinkedRepo: sess.Repo,
		ExpiresAt: now.Add(s.maxTerm()), WhileSession: true}
	switch sc.Kind {
	// the branch checked out also stands (SetStanding)
	case api.ScopePath, api.ScopeBranch:
		n.ExpiresAt, n.WhileSession = now.Add(s.touchTerm()), false
	case api.ScopeMergeRequest:
		// a provider that fails or does not know it leaves it to the session
		state, _, err := s.subjectState(ctx, sc)
		if err != nil {
			s.Log.Warn("subject lookup failed", "kind", sc.Kind, "err", err)
		} else if state.Exists && !state.Ended {
			n.UntilSubject, n.WhileSession = true, false
		}
	}
	return n
}

func (s *Server) handleTouch(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	sess, ok := s.activeSession(w, r, id)
	if !ok {
		return
	}
	var req api.TouchRequest
	if !decode(w, r, &req) || !scopeCount(w, req.Scopes) {
		return
	}
	ctx := r.Context()
	// a person with chat off is told nothing and holds nothing
	if off, err := s.chatOff(ctx, id.Person); err != nil {
		s.fail(w, r, err)
		return
	} else if off {
		writeJSON(w, http.StatusOK, api.TouchResponse{})
		return
	}
	rd := s.reader(ctx, id)
	var (
		out    api.TouchResponse
		scopes []api.Scope
		record []store.NewResponsibility
	)
	for _, sc := range req.Scopes {
		checked, no := s.checkScope(sc)
		if no == nil {
			var err error
			// what a session may not read, it records and is told nothing
			// about; a provider that fails costs the scope, not the answer
			if no, err = s.mayTake(ctx, rd, sess, checked, false); err != nil {
				s.Log.Warn("scope check failed", "kind", checked.Kind, "err", err)
				no = &refusal{http.StatusBadGateway, "provider_failed", "the provider did not answer"}
			}
		}
		if no != nil {
			out.Refused = append(out.Refused, api.RefusedScope{Scope: sc, Code: no.code, Reason: no.reason})
			continue
		}
		if checked.Kind.InRepo() {
			// the access check asked for the repository, so this costs nothing
			checked.Repo, _ = s.spelledRepo(ctx, checked.Repo)
		}
		scopes = append(scopes, checked)
		if !req.Record || sess.Private {
			continue
		}
		if checked.Kind == api.ScopeAlert || checked.Kind == api.ScopeIncident || checked.Kind == api.ScopeRepo {
			out.Refused = append(out.Refused, api.RefusedScope{Scope: sc, Code: "not_derived",
				Reason: "a " + string(checked.Kind) + " is declared, not derived"})
			continue
		}
		record = append(record, s.derived(ctx, sess, checked))
	}
	if len(record) > 0 {
		// a session full of declared ones records nothing, and is still told
		if _, err := s.Store.SaveResponsibilities(ctx, sess.ID, record); err != nil && !errors.Is(err, store.ErrResponsibilityLimit) {
			s.fail(w, r, err)
			return
		}
		touched := make([]api.Scope, len(record))
		for i, n := range record {
			touched[i] = n.Scope
		}
		s.cameToHold(ctx, sess.ID, touched)
	}
	if len(scopes) > 0 {
		if err := s.tell(rd, sess, scopes, &out); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// tell fills a touch answer with the pins the session has not seen and the
// claims of others on the scopes, and records both as told.
func (s *Server) tell(rd *reader, sess store.Session, scopes []api.Scope, out *api.TouchResponse) error {
	pins, err := s.Store.UnseenPins(rd.ctx, sess.ID, scopes, pinCandidates)
	if err != nil {
		return err
	}
	var readable []store.RoomMessage
	var ids []string
	for _, p := range pins {
		ok, err := rd.room(p.Room)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if len(readable) == api.MaxScopeNotices {
			out.More = true
			break
		}
		readable = append(readable, p)
		ids = append(ids, p.ID)
	}
	list, err := s.Store.ScopedResponsibilities(rd.ctx, scopes)
	if err != nil {
		return err
	}
	list = slices.DeleteFunc(list, func(x store.Responsibility) bool { return x.Kind != api.Claims || x.Session.ID == sess.ID })
	if list, err = rd.visible(list); err != nil {
		return err
	}
	out.Claims = ranked(list)
	out.Claims = out.Claims[:min(len(out.Claims), api.MaxScopeClaims)]
	for _, c := range out.Claims {
		ids = append(ids, c.ID)
	}
	fresh, err := s.Store.MarkSeen(rd.ctx, sess.ID, ids)
	if err != nil {
		return err
	}
	for i := range out.Claims {
		out.Claims[i].New = fresh[out.Claims[i].ID]
	}
	for _, p := range readable {
		if !fresh[p.ID] {
			continue
		}
		out.Notices = append(out.Notices, scopeNotice(p))
	}
	return nil
}

// scopeReader decides whom a posted scope reaches: sessions whose person may
// read the message's room, among the responsibilities the sender may see.
// It remembers the answers, so that deciding again inside the post's
// transaction asks neither the providers nor the database twice.
type scopeReader struct {
	s      *Server
	sender *reader
	room   store.Room
	kind   api.MessageKind
	author string
	// whole is set for a repository as a whole.
	whole bool
	seen  map[string]bool // by responsibility id
	may   map[string]bool // by workstation id
	reach api.ScopeReach
}

func (s *Server) scopeReader(sender *reader, room store.Room, kind api.MessageKind, author string, sc api.Scope) *scopeReader {
	return &scopeReader{s: s, sender: sender, room: room, kind: kind, author: author, whole: sc.Kind == api.ScopeRepo,
		seen: map[string]bool{}, may: map[string]bool{}}
}

// mayRead reports whether a session's person may read the room. An
// in-cluster agent's service is only known while it calls, so its sessions
// read the rooms they joined.
func (p *scopeReader) mayRead(sess store.Session, members []store.Session) (bool, error) {
	if strings.HasPrefix(sess.Owner.Person, "team:") {
		return slices.ContainsFunc(members, func(m store.Session) bool { return m.ID == sess.ID }), nil
	}
	if ok, cached := p.may[sess.WorkstationID]; cached {
		return ok, nil
	}
	ws, err := p.s.Store.GetWorkstation(p.sender.ctx, sess.WorkstationID)
	if err != nil {
		return false, err
	}
	ok, err := p.s.reader(p.sender.ctx, p.s.identityOf(ws)).room(p.room)
	if err == nil {
		p.may[sess.WorkstationID] = ok
	}
	return ok, err
}

func (p *scopeReader) sees(r store.Responsibility) (bool, error) {
	if ok, cached := p.seen[r.ID]; cached {
		return ok, nil
	}
	ok, err := p.sender.responsibility(r)
	if err == nil {
		p.seen[r.ID] = ok
	}
	return ok, err
}

// resolve applies the table of docs/api.md: a question wakes the claimants,
// or else those working on the scope now; a warning reaches claimants and
// those at it now or in the last hour; a note reaches nobody. A question
// about a whole repository wakes only who claims it as a whole, or else who
// declared to work on it.
func (p *scopeReader) resolve(list []store.Responsibility, members []store.Session) ([]api.Delivery, error) {
	p.reach = api.ScopeReach{Pinned: p.reach.Pinned}
	if p.kind == api.KindNote {
		return nil, nil
	}
	now := time.Now()
	var claimants, working, warned []store.Responsibility
	gone := map[string]bool{}
	for _, r := range list {
		if r.Session.ID == p.author || r.Session.EndedAt != nil && r.Kind != api.Claims {
			continue
		}
		if p.whole && p.kind == api.KindQuestion && (r.Scope.Kind != api.ScopeRepo ||
			r.Kind != api.Claims && (r.Kind != api.WorkingOn || r.Origin != api.OriginDeclared)) {
			continue
		}
		act := activity(r, now)
		if r.Kind != api.Claims && act == "" {
			continue
		}
		ok, err := p.sees(r)
		if err == nil && ok {
			ok, err = p.mayRead(r.Session, members)
		}
		if err != nil {
			return nil, err
		}
		switch {
		case !ok:
		case r.Session.EndedAt != nil:
			if r.Kind == api.Claims && !gone[r.Session.ID] {
				gone[r.Session.ID] = true
				p.reach.Stopped = append(p.reach.Stopped, api.ReachedSession{Principal: holder(r.Session), Kind: r.Kind,
					StoppedSince: r.Session.EndedAt})
			}
		default:
			warned = append(warned, r)
			if r.Kind == api.Claims {
				claimants = append(claimants, r)
			} else if r.Kind == api.WorkingOn && act == api.ActiveNow {
				working = append(working, r)
			}
		}
	}
	urgency, to := api.UrgencyBoundary, warned
	if p.kind == api.KindQuestion {
		urgency, to = api.UrgencyWake, claimants
		if len(to) == 0 {
			to = working
		}
	}
	var out []api.Delivery
	for _, r := range to {
		if slices.ContainsFunc(out, func(d api.Delivery) bool { return d.SessionID == r.Session.ID }) {
			continue
		}
		reason := api.ReasonScope
		if r.Kind == api.Claims {
			reason = api.ReasonClaim
		}
		out = append(out, api.Delivery{SessionID: r.Session.ID, Urgency: urgency, Reason: reason})
		p.reach.Sessions = append(p.reach.Sessions, api.ReachedSession{Principal: holder(r.Session), Kind: r.Kind, Urgency: urgency,
			AwaySince: awaySince(r.Session)})
	}
	p.reach.NobodyResponsible = len(out) == 0 && len(p.reach.Stopped) == 0
	return out, nil
}

// postedScope checks and resolves the scope a session posts about, from the
// repository linked. It answers the request itself when it returns false.
func (s *Server) postedScope(w http.ResponseWriter, r *http.Request, rd *reader, linked string, sc api.Scope) (*api.Scope, bool) {
	ctx := r.Context()
	if sc.Kind.InRepo() {
		ok, err := rd.repo(sc.Repo)
		if err != nil {
			s.fail(w, r, err)
			return nil, false
		}
		if !ok {
			no, err := s.forbiddenRepo(rd, linked, sc.Repo)
			if err != nil {
				s.fail(w, r, err)
				return nil, false
			}
			writeError(w, no.status, no.code, no.reason)
			return nil, false
		}
	}
	rctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	sc, _, no, err := s.resolveScope(rctx, rd, sc, resolving{linked: linked})
	if err != nil {
		s.fail(w, r, err)
		return nil, false
	}
	if no != nil {
		writeError(w, no.status, no.code, no.reason)
		return nil, false
	}
	return &sc, true
}

// addressScope adds a resolved scope to a post: whether it is pinned, and how
// it is resolved inside the post's transaction. The returned reach is filled
// by the resolution. It answers the request itself when it returns false.
func (s *Server) addressScope(w http.ResponseWriter, r *http.Request, rd *reader, room store.Room,
	post *store.NewMessage, sc api.Scope) (*api.ScopeReach, bool) {
	ctx := r.Context()
	p := s.scopeReader(rd, room, post.Kind, post.Author.SessionID, sc)
	post.Scope, post.Resolve = &sc, p.resolve
	if post.Kind == api.KindNote || post.Kind == api.KindWarning {
		state, known, err := s.subjectState(ctx, sc)
		if err != nil {
			s.Log.Warn("subject lookup failed", "kind", sc.Kind, "err", err)
		}
		// what ended already is pinned to nothing
		post.Pin = !(state.Exists && state.Ended)
		post.PinTracked = post.Pin && known && state.Exists
		p.reach.Pinned = post.Pin
	}
	// ask the providers before the transaction holds the room
	members, err := s.Store.Members(ctx, room.ID, time.Time{})
	if err == nil {
		var list []store.Responsibility
		if list, err = s.Store.ScopedResponsibilities(ctx, []api.Scope{sc}); err == nil {
			_, err = p.resolve(list, members)
		}
	}
	if err != nil {
		s.fail(w, r, err)
		return nil, false
	}
	return &p.reach, true
}

// endResponsibilities deletes those past their term and asks the subject
// providers about a bounded number of the subjects waited for. A provider
// failure ends nothing.
func (s *Server) endResponsibilities(ctx context.Context) error {
	if err := s.Store.PruneResponsibilities(ctx); err != nil {
		return err
	}
	// history is kept as long as a responsibility may last
	if err := s.Store.PrunePastResponsibilities(ctx, s.maxTerm()); err != nil {
		return err
	}
	var kinds []string
	for k := range s.Subjects {
		kinds = append(kinds, string(k))
	}
	if len(kinds) == 0 {
		return nil
	}
	due, err := s.Store.DueSubjects(ctx, kinds, subjectChecks)
	if err != nil {
		return err
	}
	for _, sc := range due {
		state, _, err := s.subjectState(ctx, sc)
		if err != nil {
			s.Log.Warn("subject lookup failed", "kind", sc.Kind, "err", err)
			state = providers.SubjectState{}
		}
		if err := s.Store.SubjectChecked(ctx, sc, state.Ended); err != nil {
			return err
		}
	}
	return nil
}
