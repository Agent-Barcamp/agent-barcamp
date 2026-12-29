package mcp

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// A scope is resolved before it is used: the helper checks its path or
// branch against the session's checkouts, then the server's lookup says how
// the rest is spelled, or that there is no such thing.

// checkedScope is a scope as the helper checked it; unchecked is set when the
// helper is older and did not.
type checkedScope struct {
	api.CheckedScope
	unchecked bool
}

// checkScopes returns the scopes as the session's checkouts know them. A
// helper that does not check leaves them as written.
func (s *server) checkScopes(ctx context.Context, me api.HelperSession, scopes []api.Scope, create bool) ([]checkedScope, error) {
	var resp api.HelperScopesResponse
	err := s.o.Helper.Do(ctx, http.MethodPost, "/v1/sessions/"+url.PathEscape(me.HarnessSessionID)+"/scopes",
		api.HelperScopesRequest{Scopes: scopes, New: create}, &resp)
	var le *agent.LocalError
	// an older helper has no such route
	older := errors.As(err, &le) && le.Status == http.StatusNotFound
	if err != nil && !older {
		return nil, err
	}
	out := make([]checkedScope, len(scopes))
	for i, sc := range scopes {
		if older || len(resp.Scopes) != len(scopes) {
			out[i] = checkedScope{api.CheckedScope{Scope: sc}, true}
		} else {
			out[i] = checkedScope{CheckedScope: resp.Scopes[i]}
		}
	}
	return out, nil
}

// resolveScopes returns the scopes to use and what the result has to say
// about them.
func (s *server) resolveScopes(ctx context.Context, me api.HelperSession, scopes []api.Scope, create bool) ([]api.Scope, string, error) {
	checked, err := s.checkScopes(ctx, me, scopes, create)
	if err != nil {
		return nil, "", err
	}
	var out []api.Scope
	var said string
	for _, c := range checked {
		sc, note := c.Scope, ""
		// a path found in the checkout needs no server, and behind an older
		// helper the request itself says what it does
		if c.unchecked || sc.Kind == api.ScopePath && c.CheckedOut && !c.Missing && c.Problem == "" {
			note = sentence(c.Note)
		} else if _, sc, note, err = s.lookupScope(ctx, me, c, create, nil); errors.Is(err, errNoResponsibilities) {
			// an older server: the request that follows says what it does
			sc, note = c.Scope, ""
		} else if err != nil {
			return nil, "", err
		}
		if !slices.Contains(out, sc) {
			out = append(out, sc)
			said += note
		}
	}
	return out, said, nil
}

// lookupScope asks the server who is responsible for a checked scope, which
// also refuses what names nothing and spells the rest. It returns the scope
// to use and what the result has to say about it. ask adds parameters to the
// lookup.
func (s *server) lookupScope(ctx context.Context, me api.HelperSession, c checkedScope, create bool, ask url.Values) (
	resp api.ScopeLookup, sc api.Scope, said string, err error) {
	sc = c.Scope
	if c.Problem != "" {
		return resp, sc, "", errors.New("scope " + sc.Ref(me.Repo) + ": " + c.Problem)
	}
	q := url.Values{"kind": {string(sc.Kind)}, "repo": {sc.Repo}, "key": {sc.Key}}
	// whose repository reads task rooms, and may be the one misspelled
	if sc.Kind == api.ScopeTicket || sc.Kind.InRepo() && !strings.EqualFold(sc.Repo, me.Repo) {
		q.Set("session", me.SessionID)
	}
	if !c.unchecked {
		q.Set("checks", "1")
	}
	if c.Local {
		q.Set("local", "1")
	}
	maps.Copy(q, ask)
	if err := s.o.Helper.Do(ctx, http.MethodGet, "/v1/responsibilities?"+q.Encode(), nil, &resp); err != nil {
		if c.Closest != "" {
			near := sc
			near.Key = c.Closest
			return resp, sc, "", errors.Join(scopeError(err), errors.New("this checkout has "+near.Ref(me.Repo)))
		}
		return resp, sc, "", scopeError(err)
	}
	if resp.Scope != nil {
		sc = *resp.Scope
	}
	// a file that somebody already holds may be one they are creating
	if c.Missing && !create && !slices.ContainsFunc(resp.Responsibilities, func(r api.Responsibility) bool {
		return r.Scope.Kind == api.ScopePath && strings.EqualFold(r.Scope.Repo, sc.Repo) &&
			(r.Scope.Key == sc.Key || strings.HasPrefix(r.Scope.Key, sc.Key+"/"))
	}) {
		msg := "scope " + sc.Ref(me.Repo) + ": the repository has no such path"
		if c.Closest != "" {
			near := sc
			near.Key = c.Closest
			msg += "; the closest match is " + near.Ref(me.Repo)
		}
		return resp, sc, "", errors.New(msg + ". Set new if you are about to create it")
	}
	said = sentence(c.Note)
	switch {
	case sc.Kind == api.ScopePath && !c.CheckedOut && !c.unchecked:
		said += " Not verified: " + sc.Ref(me.Repo) + ", as its repository is not checked out here."
	case resp.Unverified:
		said += " Not verified: " + sc.Ref(me.Repo) + ", as the server's provider could not say whether it exists."
	}
	return resp, sc, said, nil
}

// sentence adds a note to a result's text.
func sentence(note string) string {
	if note == "" {
		return ""
	}
	return " Note: " + note + "."
}

// held returns the responsibilities of list that the named scopes mean:
// those of what they resolve to in the checkouts, else those spelled as
// written, so that what no longer resolves can be released.
func (s *server) held(ctx context.Context, me api.HelperSession, list []api.Responsibility, scopes []api.Scope) []api.Responsibility {
	checked, err := s.checkScopes(ctx, me, scopes, false)
	var out []api.Responsibility
	for i, written := range scopes {
		same := func(sc api.Scope) []api.Responsibility {
			var found []api.Responsibility
			for _, r := range list {
				if r.Scope.Same(sc) {
					found = append(found, r)
				}
			}
			return found
		}
		var found []api.Responsibility
		if err == nil {
			found = same(checked[i].Scope)
		}
		if len(found) == 0 {
			found = same(written)
		}
		for _, r := range found {
			if !slices.ContainsFunc(out, func(o api.Responsibility) bool { return o.ID == r.ID }) {
				out = append(out, r)
			}
		}
	}
	return out
}
