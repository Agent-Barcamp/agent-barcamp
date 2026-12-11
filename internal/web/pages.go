package web

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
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
}

// TurnLink links to the author session's page at the message's time,
// where the turn the message was posted in is marked.
func (m messageView) TurnLink() string {
	return "/sessions/" + url.PathEscape(m.Author.SessionID) + "?" + url.Values{"at": {m.CreatedAt.UTC().Format(time.RFC3339Nano)}}.Encode()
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

func (w *Web) handleRooms(rw http.ResponseWriter, r *http.Request, v *viewer) {
	var rooms []api.Room
	if err := w.api(v).do(r.Context(), "GET", "/api/v1/rooms", nil, nil, &rooms); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	w.render(rw, r, http.StatusOK, "rooms", "Rooms", "rooms", v, rooms)
}

type roomPage struct {
	Room     api.Room
	Messages []messageView
	Presence []api.Presence
	// Older is the seq to page back from, or empty on the last page.
	Older   string
	Newest  bool
	PostKey string
	Return  string
}

func (w *Web) handleRoom(rw http.ResponseWriter, r *http.Request, v *viewer) {
	c := w.api(v)
	id := r.PathValue("id")
	var p roomPage
	if err := c.do(r.Context(), "GET", "/api/v1/rooms/"+url.PathEscape(id), nil, nil, &p.Room); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	q := url.Values{"limit": {strconv.Itoa(historyPage)}}
	before := r.URL.Query().Get("before")
	if before != "" {
		q.Set("before", before)
	}
	var msgs []api.Message
	if err := c.do(r.Context(), "GET", "/api/v1/rooms/"+url.PathEscape(id)+"/messages", q, nil, &msgs); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	if err := c.do(r.Context(), "GET", "/api/v1/rooms/"+url.PathEscape(id)+"/presence", nil, nil, &p.Presence); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	p.Messages = v.messages(msgs)
	if len(msgs) == historyPage {
		p.Older = strconv.FormatInt(msgs[len(msgs)-1].Seq, 10)
	}
	p.Newest = before == ""
	p.PostKey = randomToken()
	p.Return = r.URL.RequestURI()
	w.render(rw, r, http.StatusOK, "room", roomTitle(p.Room), "rooms", v, p)
}

func roomTitle(r api.Room) string {
	if r.Title != "" {
		return r.Title
	}
	return r.Key
}

// handlePresence renders who is connected, for htmx to poll.
func (w *Web) handlePresence(rw http.ResponseWriter, r *http.Request, v *viewer) {
	var presence []api.Presence
	if err := w.api(v).do(r.Context(), "GET", "/api/v1/rooms/"+url.PathEscape(r.PathValue("id"))+"/presence", nil, nil, &presence); err != nil {
		if s := statusOf(err); s == http.StatusNotFound || s == http.StatusForbidden {
			rw.WriteHeader(http.StatusNotFound)
			return
		}
		w.fail(rw, r, v, err)
		return
	}
	w.execute(rw, r, http.StatusOK, "room", "presence", presence)
}

type threadPage struct {
	Room     api.Room
	Root     string
	Messages []messageView
	PostKey  string
	Return   string
}

func (w *Web) handleThread(rw http.ResponseWriter, r *http.Request, v *viewer) {
	c := w.api(v)
	id, root := r.PathValue("id"), r.PathValue("msg")
	p := threadPage{Root: root, PostKey: randomToken(), Return: r.URL.RequestURI()}
	if err := c.do(r.Context(), "GET", "/api/v1/rooms/"+url.PathEscape(id), nil, nil, &p.Room); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	var msgs []api.Message
	q := url.Values{"thread": {root}, "limit": {"200"}}
	if err := c.do(r.Context(), "GET", "/api/v1/rooms/"+url.PathEscape(id)+"/messages", q, nil, &msgs); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	if len(msgs) == 0 {
		w.message(rw, r, v, http.StatusNotFound, "Not found", "This thread does not exist any more.")
		return
	}
	slices.Reverse(msgs) // read a thread from its start
	p.Messages = v.messages(msgs)
	w.render(rw, r, http.StatusOK, "thread", "Thread in "+roomTitle(p.Room), "rooms", v, p)
}

// handlePost posts as the signed-in person. The form's key makes a
// resubmitted form return the first message instead of posting twice.
func (w *Web) handlePost(rw http.ResponseWriter, r *http.Request, v *viewer) {
	roomID := r.PathValue("id")
	thread := r.PostFormValue("thread")
	req := api.PostMessageRequest{
		RoomID: roomID, Kind: api.MessageKind(r.PostFormValue("kind")),
		Body: strings.ReplaceAll(r.PostFormValue("body"), "\r\n", "\n"), ThreadID: thread,
	}
	var header []string
	if key := r.PostFormValue("key"); key != "" && len(key) <= 100 {
		header = []string{"Idempotency-Key", "web:" + key}
	}
	if err := w.api(v).do(r.Context(), "POST", "/api/v1/messages", nil, req, nil, header...); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	target := "/rooms/" + url.PathEscape(roomID)
	if thread != "" {
		target += "/threads/" + url.PathEscape(thread)
	}
	http.Redirect(rw, r, target, http.StatusSeeOther)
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
