package web

import (
	"cmp"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// historyPage is how many messages a room page shows.
const historyPage = 50

// messageView is a message with what the viewer may do with it.
type messageView struct {
	api.Message
	CanDelete bool
	// Thread is the id of the thread the message starts or belongs to.
	Thread string
	// RootExcerpt is the first words of the message a reply's thread
	// starts with, when known.
	RootExcerpt string
	// FirstUnread marks the oldest message new since the viewer's last
	// visit.
	FirstUnread bool
}

// TurnLink links to the author session's page at the message's time,
// where the turn the message was posted in is marked.
func (m messageView) TurnLink() string {
	return "/sessions/" + url.PathEscape(m.Author.SessionID) + "?" + url.Values{"at": {m.CreatedAt.UTC().Format(time.RFC3339Nano)}}.Encode()
}

// ThreadLink opens the message's thread beside its room's conversation.
func (m messageView) ThreadLink() string {
	return threadLink(m.RoomID, m.Thread)
}

func threadLink(room, thread string) string {
	return "/rooms/" + url.PathEscape(room) + "?" + url.Values{"thread": {thread}}.Encode()
}

// messageLink opens a message in its thread; a message that starts one
// has no threadID.
func messageLink(room, threadID, id string) string {
	return threadLink(room, cmp.Or(threadID, id)) + "#t-" + url.PathEscape(id)
}

func (v *viewer) messages(msgs []api.Message) []messageView {
	out := make([]messageView, len(msgs))
	for i, m := range msgs {
		thread := m.ThreadID
		if thread == "" {
			thread = m.ID
		}
		// The server decides; this only hides buttons that would fail.
		out[i] = messageView{Message: m, CanDelete: v.ID.Owns(m.Author.Person) || v.Admin, Thread: thread}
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
