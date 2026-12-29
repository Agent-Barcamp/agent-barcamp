package web

import (
	"cmp"
	"errors"
	"net/http"
	"net/url"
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

// Link opens the message in its thread, beside its room's conversation.
func (p pinView) Link() string {
	return messageLink(p.Room.ID, p.ThreadID, p.ID)
}

// Text is the message's subject, or else its first words.
func (p pinView) Text() string { return cmp.Or(p.Subject, excerpt(plain(p.Body), 30)) }

func (w *Web) handleResponsibilities(rw http.ResponseWriter, r *http.Request, v *viewer) {
	q := r.URL.Query()
	p := responsibilitiesPage{
		Scope: strings.TrimSpace(q.Get("scope")), Repo: strings.Trim(strings.TrimSpace(q.Get("repo")), "/"),
		ScopeKind: q.Get("scope_kind"), Kind: q.Get("kind"), Person: q.Get("person"), Session: q.Get("session"),
		Claims: q.Get("claims") != "", ScopeKinds: api.ScopeKinds,
		Relations: []api.ResponsibilityKind{api.Claims, api.WorkingOn, api.Reviewing, api.WaitingOn},
	}
	show := func(status int) {
		w.render(rw, r, status, "responsibilities", "Responsibilities", "responsibilities", v, p)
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
		setNonEmpty(aq, "kind", string(sc.Kind), "repo", sc.Repo, "key", sc.Key, "before", q.Get("before"))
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
