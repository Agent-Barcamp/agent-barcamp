package web

import (
	"context"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// The thread page: a message with what answers it, or what it answers.

type threadPage struct {
	// About is what the thread is about, nil when nothing says; Direct is
	// set for a thread between two sessions, Between.
	About   *api.Scope
	Direct  bool
	Between []party
	// Root started the thread, nil once it is deleted; Replies are a page
	// of the others, oldest first.
	Root    *messageView
	Replies []messageView
	// ID is the id of the message the thread started with.
	ID string
	// Older is the seq to page back from, or empty when no reply is older.
	Older  string
	Newest bool
	// Return is where deleting a reply leads back to.
	Return string
	// KeptDays is how long the thread's messages are kept, 0 when unknown.
	KeptDays int
	// NewestSeq is the seq of the newest message shown, for live updates.
	NewestSeq int64
}

// party is one end of a direct thread.
type party struct{ Name, Link string }

// threadMessages returns a page of the thread of a message, newest first.
func (w *Web) threadMessages(ctx context.Context, v *viewer, id string, q url.Values) (api.MessagePage, error) {
	var p api.MessagePage
	err := w.api(v).do(ctx, "GET", "/api/v1/messages/"+url.PathEscape(id)+"/thread", q, nil, &p)
	return p, err
}

func (w *Web) handleThread(rw http.ResponseWriter, r *http.Request, v *viewer) {
	ctx := r.Context()
	var m api.MessageLookup
	if err := w.api(v).do(ctx, "GET", "/api/v1/messages/"+url.PathEscape(r.PathValue("id")), nil, nil, &m); err != nil {
		w.fail(rw, r, v, err)
		return
	}
	p := threadPage{ID: m.ThreadID}
	root := m.ThreadRoot
	if m.ThreadID == "" {
		p.ID, root = m.ID, &m.Message
	}
	// The root stands first on every page, so the pages are of what
	// follows it.
	q := url.Values{"limit": {strconv.Itoa(historyPage)}}
	if root != nil {
		q.Set("after", strconv.FormatInt(root.Seq, 10))
		p.NewestSeq = root.Seq
	}
	before := r.URL.Query().Get("before")
	setNonEmpty(q, "before", before)
	replies, err := w.threadMessages(ctx, v, m.ID, q)
	if err != nil {
		w.fail(rw, r, v, err)
		return
	}
	isNamed := func(x api.Message) bool { return x.ID == m.ID }
	// A link to a reply older than the newest page shows the page that
	// ends with it.
	if before == "" && m.ThreadID != "" && !slices.ContainsFunc(replies.Messages, isNamed) {
		before = strconv.FormatInt(m.Seq+1, 10)
		q.Set("before", before)
		if replies, err = w.threadMessages(ctx, v, m.ID, q); err != nil {
			w.fail(rw, r, v, err)
			return
		}
	}
	p.Newest = before == ""
	msgs := replies.Messages
	if len(msgs) > 0 {
		p.NewestSeq = msgs[0].Seq
	}
	if replies.Truncated {
		p.Older = strconv.FormatInt(replies.NextBefore, 10)
	}
	slices.Reverse(msgs) // a thread reads from its start
	p.About = subjectOf(m.About, m.Room)
	p.Direct = m.Direct
	if root != nil && root.About != nil {
		p.About = root.About
	}
	p.Return = messageLink(p.ID)
	views := func(msgs ...api.Message) []messageView {
		out := v.messages(msgs)
		for i := range out {
			out[i].InThread = true
			out[i].Named = out[i].ID == m.ID
			// the page's head says it already
			out[i].ShowDirect = false
			if s := out[i].Shows; s != nil && p.About != nil && *s == *p.About {
				out[i].Shows = nil
			}
		}
		return out
	}
	title := "Thread"
	if root != nil {
		p.Root = &views(*root)[0]
		p.KeptDays = int(math.Round(root.ExpiresAt.Sub(root.CreatedAt).Hours() / 24))
		if root.Subject != "" {
			title = root.Subject
		}
	}
	p.Replies = views(msgs...)
	p.Between = w.parties(ctx, v, m.Between)
	// the header's search can keep to the repository the thread is about
	pg := page{Title: title, V: v, Data: p, Search: searchIn(p.About)}
	if p.Newest {
		pg.LiveThread = p.ID
	}
	w.renderPage(rw, r, http.StatusOK, "thread", pg)
}

// parties are the two ends of a direct thread, each linked to its session
// where the viewer may read that.
func (w *Web) parties(ctx context.Context, v *viewer, between []api.Principal) []party {
	out := make([]party, len(between))
	for i, end := range between {
		// an end without a session is a person who wrote from the web
		// before 0.6.0
		out[i].Name = who(end)
		if end.SessionID == "" {
			continue
		}
		if end.SessionHandle != "" {
			out[i].Name = end.SessionHandle + " · " + out[i].Name
		}
		if end.SessionName != "" {
			out[i].Name += " · " + end.SessionName
		}
		var s api.Session
		if err := w.api(v).do(ctx, "GET", "/api/v1/sessions/"+url.PathEscape(end.SessionID), nil, nil, &s); err == nil {
			out[i].Link = "/sessions/" + url.PathEscape(s.ID)
		}
	}
	return out
}

// handleSince renders a thread's replies after a seq, oldest first, for
// the page to add. A page too far behind for one answer reloads.
func (w *Web) handleSince(rw http.ResponseWriter, r *http.Request, v *viewer) {
	after, err := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if err != nil || after < 0 {
		rw.WriteHeader(http.StatusBadRequest)
		return
	}
	id := r.PathValue("id")
	page, err := w.threadMessages(r.Context(), v, id, url.Values{"limit": {strconv.Itoa(historyPage)}, "after": {strconv.FormatInt(after, 10)}})
	if err != nil {
		if s := statusOf(err); s == http.StatusNotFound || s == http.StatusForbidden || s == http.StatusBadRequest {
			rw.WriteHeader(http.StatusNotFound)
			return
		}
		w.fail(rw, r, v, err)
		return
	}
	if page.Truncated {
		// more is new than one page holds
		rw.Header().Set("X-Barcamp-Reload", "1")
	}
	fresh := page.Messages
	slices.Reverse(fresh)
	views := v.messages(fresh)
	for i := range views {
		views[i].InThread, views[i].ShowDirect, views[i].Shows = true, false, views[i].Scope
	}
	w.execute(rw, r, http.StatusOK, "thread", "messages", messagesCtx{Messages: views, CSRF: v.CSRF, Return: safeReturn(r.URL.Query().Get("return"), messageLink(id))})
}

// handleOldRoom sends a link to a room of the UI before 0.18.0 to what took
// its place. It tells nobody whether there is such a room: one the viewer
// may not read leads where one that never was does.
func (w *Web) handleOldRoom(rw http.ResponseWriter, r *http.Request, v *viewer) {
	if msg := r.URL.Query().Get("thread"); msg != "" {
		http.Redirect(rw, r, messageLink(msg), http.StatusSeeOther)
		return
	}
	var room api.Room
	err := w.api(v).do(r.Context(), "GET", "/api/v1/rooms/"+url.PathEscape(r.PathValue("id")), nil, nil, &room)
	switch statusOf(err) {
	case 0:
		if err != nil {
			w.fail(rw, r, v, err)
			return
		}
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound:
	default:
		w.fail(rw, r, v, err)
		return
	}
	target := "/"
	if sc := subjectOf(nil, &api.RoomLink{Kind: room.Kind, Key: room.Key}); sc != nil {
		target = scopeLink(*sc)
	}
	http.Redirect(rw, r, target, http.StatusSeeOther)
}
