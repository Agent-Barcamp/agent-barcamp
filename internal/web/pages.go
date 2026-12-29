package web

import (
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// historyPage is how many messages a thread page shows at once.
const historyPage = 50

// messageView is a message with what the viewer may do with it.
type messageView struct {
	api.Message
	CanDelete bool
	// Shows is what the message's line about it names, if anything, and
	// ShowDirect has it say that the message is direct.
	Shows      *api.Scope
	ShowDirect bool
	// InThread is set on a thread page, Named for the message its address
	// names.
	InThread, Named bool
}

// TurnLink links to the author session's page at the message's time,
// where the turn the message was posted in is marked.
func (m messageView) TurnLink() string {
	return "/sessions/" + url.PathEscape(m.Author.SessionID) + "?" + url.Values{"at": {m.CreatedAt.UTC().Format(time.RFC3339Nano)}}.Encode()
}

// messageLink opens a message in its thread.
func messageLink(id string) string { return "/messages/" + url.PathEscape(id) }

// scopeLink is the page of a scope.
func scopeLink(s api.Scope) string {
	return "/responsibilities?" + url.Values{"scope": {s.Ref("")}}.Encode()
}

// scopeName names what a message is about in a line of a list.
func scopeName(s api.Scope) string {
	switch s.Kind {
	case api.ScopeRepo:
		return s.Repo
	case api.ScopeTicket:
		return s.Key
	case api.ScopeMergeRequest:
		return s.Repo + "!" + s.Key
	case api.ScopePath, api.ScopeBranch:
		return s.Repo + ":" + s.Key
	}
	return string(s.Kind) + ":" + s.Key
}

// subjectOf is what to show for a message that may name what it is about:
// else the repository or ticket it was posted for, if any.
func subjectOf(about *api.Scope, room *api.RoomLink) *api.Scope {
	switch {
	case about != nil || room == nil:
		return about
	case room.Kind == api.RoomRepo:
		return &api.Scope{Kind: api.ScopeRepo, Repo: room.Key}
	case room.Kind == api.RoomTask:
		return &api.Scope{Kind: api.ScopeTicket, Key: room.Key}
	}
	return nil
}

func (v *viewer) messages(msgs []api.Message) []messageView {
	out := make([]messageView, len(msgs))
	for i, m := range msgs {
		about := m.About
		if about == nil {
			about = m.Scope
		}
		// The server decides; this only hides buttons that would fail.
		out[i] = messageView{Message: m, CanDelete: v.ID.Owns(m.Author.Person) || v.Admin, Shows: about, ShowDirect: m.Direct}
	}
	return out
}

func (w *Web) handleDeleteMessage(rw http.ResponseWriter, r *http.Request, v *viewer) {
	if err := w.api(v).do(r.Context(), "DELETE", "/api/v1/messages/"+url.PathEscape(r.PathValue("id")), nil, nil, nil); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	http.Redirect(rw, r, safeReturn(r.PostFormValue("return"), "/me"), http.StatusSeeOther)
}

// setNonEmpty sets the given key and value pairs whose value is not empty.
func setNonEmpty(q url.Values, kv ...string) {
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] != "" {
			q.Set(kv[i], kv[i+1])
		}
	}
}

type sessionsPage struct {
	// Attribute filters by one attribute, name=value.
	Repo, Attribute, Person string
	Sessions                []api.Session
	Older                   string
}

const sessionsPageSize = 50

func (w *Web) handleSessions(rw http.ResponseWriter, r *http.Request, v *viewer) {
	q := r.URL.Query()
	p := sessionsPage{Repo: q.Get("repo"), Attribute: q.Get("attribute"), Person: q.Get("person")}
	aq := url.Values{"limit": {strconv.Itoa(sessionsPageSize)}}
	setNonEmpty(aq, "repo", p.Repo, "attribute", p.Attribute, "person", p.Person, "before", q.Get("before"))
	if err := w.api(v).do(r.Context(), "GET", "/api/v1/sessions", aq, nil, &p.Sessions); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	if len(p.Sessions) == sessionsPageSize {
		last := p.Sessions[len(p.Sessions)-1].StartedAt
		older := url.Values{"before": {last.Format(time.RFC3339Nano)}}
		setNonEmpty(older, "repo", p.Repo, "attribute", p.Attribute, "person", p.Person)
		p.Older = "/sessions?" + older.Encode()
	}
	w.render(rw, r, http.StatusOK, "sessions", "Sessions", "sessions", v, p)
}

func (w *Web) handleRevoke(rw http.ResponseWriter, r *http.Request, v *viewer) {
	if err := w.api(v).do(r.Context(), "DELETE", "/api/v1/workstations/"+url.PathEscape(r.PathValue("id")), nil, nil, nil); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	http.Redirect(rw, r, "/me?revoked=1", http.StatusSeeOther)
}
