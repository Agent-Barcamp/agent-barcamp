package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/providers"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

// resolveTimeout bounds what one request waits for providers to say whether
// its scopes exist; what they have not said by then is taken unverified.
const resolveTimeout = 5 * time.Second

// resolving is what a request says about the scope it names.
type resolving struct {
	// linked is the repository of the caller's session, "" without one.
	linked string
	// checks is set by a caller that looked for branches in its checkout,
	// and local when it found this one. Without checks a branch may be one
	// the caller has not pushed.
	checks, local bool
}

// resolveScope returns a scope of the right form in the one spelling of the
// thing it names, or why there is no such thing. unverified is set when a
// provider could not say; ctx bounds the questions to providers. What the
// caller may not read stays as written, so that it answers as what does not
// exist.
func (s *Server) resolveScope(ctx context.Context, rd *reader, sc api.Scope, how resolving) (
	out api.Scope, unverified bool, no *refusal, err error) {
	known := true
	switch {
	case sc.Kind.InRepo():
		if ok, err := rd.repo(sc.Repo); err != nil || !ok {
			return sc, false, nil, err
		}
		sc.Repo, known = s.spelledRepo(ctx, sc.Repo)
		unverified = !known && sc.Kind == api.ScopeRepo
	case sc.Kind == api.ScopeTicket:
		if ok, err := rd.ticket(sc.Key, how.linked); err != nil || !ok {
			return sc, false, nil, err
		}
		task, err := s.Tasks.Lookup(ctx, sc.Key)
		switch {
		case err != nil:
			s.Log.Warn("ticket lookup failed", "err", err)
			return sc, true, nil, nil
		case !task.Exists:
			no, err = s.unknownSubject(ctx, rd, sc)
			return sc, false, no, err
		case providers.ValidKey(s.Tasks, task.Key):
			sc.Key = task.Key
		}
	}
	switch sc.Kind {
	case api.ScopeMergeRequest:
		if n := strings.TrimLeft(sc.Key, "0"); n != "" {
			sc.Key = n
		}
	case api.ScopeBranch:
		if !how.checks || how.local {
			return sc, unverified, nil, nil
		}
	default:
		return sc, unverified, nil, nil
	}
	p := s.Subjects[sc.Kind]
	if p == nil {
		return sc, false, nil, nil
	}
	if !known {
		return sc, true, nil, nil
	}
	state, err := p.Subject(ctx, sc.Repo, sc.Key)
	if err != nil {
		s.Log.Warn("subject lookup failed", "kind", sc.Kind, "err", err)
		return sc, true, nil, nil
	}
	if state.Exists {
		return sc, false, nil, nil
	}
	// what somebody holds or wrote about exists for those who see that
	if ok, err := s.heard(rd, sc); err != nil || ok {
		return sc, false, nil, err
	}
	if h, ok := p.(providers.SubjectHistory); ok {
		existed, err := h.Existed(ctx, sc.Repo, sc.Key)
		if err != nil {
			s.Log.Warn("subject lookup failed", "kind", sc.Kind, "err", err)
		}
		if err != nil || existed {
			return sc, err != nil, nil, nil
		}
	}
	no, err = s.unknownSubject(ctx, rd, sc)
	return sc, false, no, err
}

// spelledRepo returns a repository as the access provider writes it. known
// is false when the provider could not say.
func (s *Server) spelledRepo(ctx context.Context, repo string) (spelled string, known bool) {
	speller, ok := s.Access.(providers.RepoSpeller)
	if !ok {
		return repo, true
	}
	name, err := speller.RepoSpelling(ctx, repo)
	if err != nil {
		s.Log.Warn("repository lookup failed", "err", err)
	}
	if name == "" {
		return repo, false
	}
	// another name, as of a renamed project, is not another spelling
	if !strings.EqualFold(name, repo) {
		return repo, true
	}
	return name, true
}

// heard reports whether the caller may see a responsibility for exactly the
// scope, or a pinned message about it.
func (s *Server) heard(rd *reader, sc api.Scope) (bool, error) {
	list, err := s.Store.ScopedResponsibilities(rd.ctx, []api.Scope{sc})
	if err != nil {
		return false, err
	}
	list = slices.DeleteFunc(list, func(r store.Responsibility) bool { return r.Scope != sc })
	if list, err = rd.visible(list); err != nil || len(list) > 0 {
		return len(list) > 0, err
	}
	rooms, err := s.Store.PinRooms(rd.ctx, store.PinScopes{Scopes: []api.Scope{sc}})
	if err != nil {
		return false, err
	}
	for _, room := range rooms {
		if ok, err := rd.room(room); err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// heldScopes returns, of all responsibilities the caller may see, one scope
// for each group that keep keeps: every ticket, and every repository of each
// kind within one, but not every key in it.
func (s *Server) heldScopes(rd *reader, keep func(api.Scope) bool) ([]api.Scope, error) {
	groups, err := s.Store.ResponsibilityGroups(rd.ctx)
	if err != nil {
		return nil, err
	}
	var out []api.Scope
	for _, g := range groups {
		if !keep(g.Scope) {
			continue
		}
		ok, err := rd.responsibility(g.Responsibility)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, g.Scope)
		}
	}
	return out, nil
}

// heldKeys returns the keys the caller may see held of the kind of sc, in its
// repository if it has one.
func (s *Server) heldKeys(rd *reader, sc api.Scope) ([]string, error) {
	if sc.Kind.InRepo() {
		if ok, err := rd.repo(sc.Repo); err != nil || !ok {
			return nil, err
		}
		return s.Store.ScopeKeys(rd.ctx, sc.Kind, sc.Repo)
	}
	held, err := s.heldScopes(rd, func(o api.Scope) bool { return o.Kind == sc.Kind })
	var keys []string
	for _, o := range held {
		keys = append(keys, o.Key)
	}
	return keys, err
}

// unknownSubject refuses a scope that names nothing, naming what it may
// misspell among what the caller may read.
func (s *Server) unknownSubject(ctx context.Context, rd *reader, sc api.Scope) (*refusal, error) {
	keys, err := s.heldKeys(rd, sc)
	if err != nil {
		return nil, err
	}
	if l, ok := s.Subjects[sc.Kind].(providers.SubjectLister); ok {
		more, err := l.Keys(ctx, sc.Repo, sc.Key)
		if err != nil {
			s.Log.Warn("subject lookup failed", "kind", sc.Kind, "err", err)
		}
		keys = append(keys, more...)
	}
	no := unknown(sc.Kind)
	if best := api.Closest(sc.Key, keys); best != "" {
		sc.Key = best
		no.reason += "; the closest match is " + sc.Ref("")
	}
	return no, nil
}

// unknown refuses a subject the provider does not know.
func unknown(kind api.ScopeKind) *refusal {
	return &refusal{http.StatusNotFound, "not_found", "the provider does not know this " + string(kind)}
}

// unreadable refuses a repository the caller may not read.
func unreadable() *refusal {
	return &refusal{http.StatusForbidden, "forbidden", "you may not read this repository"}
}

// unreadableTicket refuses a ticket the caller may not read.
func unreadableTicket() *refusal {
	return &refusal{http.StatusForbidden, "forbidden", "you may not read this ticket"}
}

// forbiddenRepo refuses a repository the caller may not read, which answers
// as one that does not exist, naming the readable one it may misspell: that
// of the caller's session or of a responsibility they may see.
func (s *Server) forbiddenRepo(rd *reader, linked, repo string) (*refusal, error) {
	no := unreadable()
	held, err := s.heldScopes(rd, func(o api.Scope) bool { return o.Kind.InRepo() && api.Closest(repo, []string{o.Repo}) != "" })
	if err != nil {
		return nil, err
	}
	var readable []string
	for _, name := range append(held, api.Scope{Repo: linked}) {
		ok, err := rd.repo(name.Repo)
		if err != nil {
			return nil, err
		}
		if ok {
			readable = append(readable, name.Repo)
		}
	}
	if best := api.Closest(repo, readable); best != "" {
		no.reason += "; did you mean " + best + "?"
	}
	return no, nil
}
