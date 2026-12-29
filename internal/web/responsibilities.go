package web

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// The Responsibilities page: who is responsible for what, across sessions.

// relationWords name a responsibility's kind in the list and its filter.
var relationWords = map[api.ResponsibilityKind]string{
	api.Claims: "claims", api.WorkingOn: "working on", api.Reviewing: "reviewing", api.WaitingOn: "waiting on",
}

// scopeWords name the kinds of scopes.
var scopeWords = map[api.ScopeKind]string{
	api.ScopePath: "path", api.ScopeBranch: "branch", api.ScopeMergeRequest: "merge request", api.ScopeTicket: "ticket",
	api.ScopeAlert: "alert", api.ScopeIncident: "incident", api.ScopeRepo: "repository",
}

type responsibilitiesPage struct {
	// Scope is what the search box asks who is responsible for; Repo is
	// then the repository of a bare path or "!N", and else a filter.
	Scope, Repo string
	// The other filters of the list.
	ScopeKind, Kind, Person, Session string
	Claims                           bool
	// Asked is the scope the search looked up, as it can be pasted again.
	Asked string
	// Error says in words why the scope cannot be looked up.
	Error string
	Rows  []responsibilityRow
	// Pins are those about the scope searched for; in the list they are
	// with their scope's rows.
	Pins           []pinView
	More, MorePins bool
	// History is that of the scope searched for, nil if it has none;
	// Messages are a page of its messages.
	History  *api.ScopeHistory
	Messages []pinView
	// Older and Newest link to the other pages of the messages.
	Older, Newest string
	// Next and First link to the other pages of the list.
	Next, First string
	Filtered    bool
	// Presence is who is at the scope searched for; PresenceURL polls it,
	// empty where the server knows none.
	Presence    []api.Presence
	PresenceURL string
	// Version names the messages shown, for live updates.
	Version string
	// What the list can be filtered by.
	Repos      []string
	Holders    []api.Principal
	ScopeKinds []api.ScopeKind
	Relations  []api.ResponsibilityKind
}

type responsibilityRow struct {
	api.ListedResponsibility
	// Pins follow the last row of their scope.
	Pins []pinView
}

// Ref names the row's scope with its repository, as the search box reads it.
func (r responsibilityRow) Ref() string { return r.Scope.Ref("") }

// pinView is a message under its scope, pinned or of its history.
type pinView struct{ api.ScopeNotice }

// Link opens the message in its thread.
func (p pinView) Link() string { return messageLink(p.ID) }

// Text is the message's subject, or else its first words.
func (p pinView) Text() string { return cmp.Or(p.Subject, excerpt(plain(p.Body), 30)) }

// About is what the message is about.
func (p pinView) About() *api.Scope { return cmp.Or(p.ScopeNotice.About, p.Scope) }

// excerpt returns the first words of a text, with an ellipsis when cut.
func excerpt(s string, words int) string {
	f := strings.Fields(s)
	if len(f) <= words {
		return strings.Join(f, " ")
	}
	return strings.Join(f[:words], " ") + "…"
}

// scopeQuery asks the API about a scope.
func scopeQuery(s api.Scope) url.Values {
	q := url.Values{}
	setNonEmpty(q, "kind", string(s.Kind), "repo", s.Repo, "key", s.Key)
	return q
}

// scopeVersion names the messages a scope's answer holds, so that a page
// sees when it has others to show.
func scopeVersion(res api.ResponsibilityOverview) string {
	msgs := res.Pins
	if res.History != nil {
		msgs = append(slices.Clone(msgs), res.History.Messages...)
	}
	h := sha256.New()
	for _, m := range msgs {
		fmt.Fprintf(h, "%s %d\n", m.ID, m.Replies)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// presenceQuery asks who is at a scope: at its repository, or its ticket;
// nil for a scope that has neither.
func presenceQuery(s api.Scope) url.Values {
	switch {
	case s.Kind == api.ScopeTicket:
		return url.Values{"ticket": {s.Key}}
	case s.Repo != "":
		return url.Values{"repo": {s.Repo}}
	}
	return nil
}

// presence returns who is at a repository or ticket.
func (w *Web) presence(ctx context.Context, v *viewer, q url.Values) ([]api.Presence, error) {
	var presence []api.Presence
	err := w.api(v).do(ctx, "GET", "/api/v1/presence", q, nil, &presence)
	return presence, err
}

// handlePresence renders who is at a repository or ticket, for htmx to
// poll.
func (w *Web) handlePresence(rw http.ResponseWriter, r *http.Request, v *viewer) {
	q := url.Values{}
	setNonEmpty(q, "repo", r.URL.Query().Get("repo"), "ticket", r.URL.Query().Get("ticket"))
	presence, err := w.presence(r.Context(), v, q)
	if err != nil {
		if s := statusOf(err); s == http.StatusNotFound || s == http.StatusForbidden {
			rw.WriteHeader(http.StatusNotFound)
			return
		}
		w.fail(rw, r, v, err)
		return
	}
	w.execute(rw, r, http.StatusOK, "responsibilities", "presence", presence)
}

func (w *Web) handleResponsibilities(rw http.ResponseWriter, r *http.Request, v *viewer) {
	q := r.URL.Query()
	p := responsibilitiesPage{
		Scope: strings.TrimSpace(q.Get("scope")), Repo: strings.Trim(strings.TrimSpace(q.Get("repo")), "/"),
		ScopeKind: q.Get("scope_kind"), Kind: q.Get("kind"), Person: q.Get("person"), Session: q.Get("session"),
		Claims: q.Get("claims") != "", ScopeKinds: api.ScopeKinds,
		Relations: []api.ResponsibilityKind{api.Claims, api.WorkingOn, api.Reviewing, api.WaitingOn},
	}
	var at *api.Scope
	show := func(status int) {
		pg := page{Title: "Responsibilities", Nav: "responsibilities", V: v, Data: p, Search: searchIn(at)}
		if at != nil {
			pg.Title = scopeName(*at)
			if p.Newest == "" {
				pg.LiveScope = p.Asked
			}
		}
		w.renderPage(rw, r, status, "responsibilities", pg)
	}
	aq := url.Values{}
	if p.Scope != "" {
		// read as barcamp_who reads it, so that both answer alike
		sc, err := api.ParseScope(p.Scope, p.Repo)
		if err != nil {
			p.Error = err.Error()
			show(http.StatusBadRequest)
			return
		}
		p.Asked = sc.Ref("")
		aq = scopeQuery(sc)
		setNonEmpty(aq, "before", q.Get("before"))
		if q.Has("before") {
			newest := r.URL.Query()
			newest.Del("before")
			p.Newest = pageLink("/responsibilities", newest)
		}
	} else {
		holds := p.Kind
		if p.Claims {
			holds = string(api.Claims)
		}
		setNonEmpty(aq, "repo", p.Repo, "scope_kind", p.ScopeKind, "holds", holds, "person", p.Person, "session", p.Session)
		p.Filtered = len(aq) > 0
		if n, err := strconv.Atoi(q.Get("offset")); err == nil && n > 0 {
			aq.Set("offset", strconv.Itoa(n))
			first := r.URL.Query()
			first.Del("offset")
			p.First = pageLink("/responsibilities", first)
		}
	}
	var res api.ResponsibilityOverview
	if err := w.api(v).do(r.Context(), "GET", "/api/v1/responsibilities/overview", aq, nil, &res); err != nil {
		var ae *apiError
		if p.Scope == "" || !errors.As(err, &ae) || ae.Status != http.StatusBadRequest {
			w.fail(rw, r, v, err)
			return
		}
		p.Error = ae.Body.Message
		show(http.StatusBadRequest)
		return
	}
	p.More, p.MorePins, p.Repos, p.Holders = res.More, res.MorePins, res.Repos, res.Holders
	if p.Scope != "" {
		sc, _ := api.ParseScope(p.Asked, "") // as parsed above
		at, p.Version = &sc, scopeVersion(res)
		if pq := presenceQuery(sc); pq != nil {
			presence, err := w.presence(r.Context(), v, pq)
			// nothing to show to who may not read it
			if s := statusOf(err); err != nil && s != http.StatusNotFound && s != http.StatusForbidden {
				w.fail(rw, r, v, err)
				return
			} else if err == nil {
				p.Presence, p.PresenceURL = presence, "/presence?"+pq.Encode()
			}
		}
	}
	if h := res.History; h != nil {
		p.History = h
		for _, m := range h.Messages {
			p.Messages = append(p.Messages, pinView{m})
		}
		if h.NextBefore > 0 {
			older := r.URL.Query()
			older.Set("before", strconv.FormatInt(h.NextBefore, 10))
			p.Older = pageLink("/responsibilities", older)
		}
	}
	if res.NextOffset > 0 {
		next := r.URL.Query()
		next.Set("offset", strconv.Itoa(res.NextOffset))
		p.Next = pageLink("/responsibilities", next)
	}
	for _, x := range res.Responsibilities {
		p.Rows = append(p.Rows, responsibilityRow{ListedResponsibility: x})
	}
	pins := map[api.Scope][]pinView{}
	for _, n := range res.Pins {
		if p.Scope != "" {
			p.Pins = append(p.Pins, pinView{n})
		} else if n.Scope != nil {
			pins[*n.Scope] = append(pins[*n.Scope], pinView{n})
		}
	}
	for i := range p.Rows {
		if i == len(p.Rows)-1 || p.Rows[i+1].Scope != p.Rows[i].Scope {
			p.Rows[i].Pins = pins[p.Rows[i].Scope]
		}
	}
	show(http.StatusOK)
}

// pageLink is path with the query, if it has any.
func pageLink(path string, q url.Values) string {
	if len(q) == 0 {
		return path
	}
	return path + "?" + q.Encode()
}
