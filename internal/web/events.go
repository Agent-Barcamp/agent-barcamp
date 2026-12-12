package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

// Live updates
//
// A page keeps one Server-Sent Events stream open at /events. The stream
// does not carry the server's events themselves: those are addressed to
// workstations, not to a person's browser. It carries what a page shows of
// them, as the API answers for the signed-in person: "inbox" with the count
// of what waits for them, and, for a room's page, "room" with the room's
// newest message seq. The page then fetches what changed as rendered HTML,
// so every permission check stays in the API.
//
// The server's fan-out (Config.Signals) says when anything may have
// changed; without it, or when signals are lost, the stream looks again at
// Config.EventPoll. A page without the stream still works and shows the
// news on its next load.

// Signals announces that new events may exist; fanout.Fanout is one.
type Signals interface {
	Subscribe() (<-chan int64, func())
}

// Defaults of the live updates.
const (
	// defaultEventPoll is how often a stream looks again without a signal.
	defaultEventPoll = 20 * time.Second
	// eventSettle merges the signals of a burst of events into one look.
	eventSettle = 300 * time.Millisecond
	// eventKeepAlive keeps proxies from closing a quiet stream.
	eventKeepAlive = 25 * time.Second
)

// liveState is what a stream last told its page.
type liveState struct {
	Inbox int
	// Seq is the room's newest message seq; -1 before the first look.
	Seq int64
}

// look reads the state a page shows: the inbox count and, for a room, its
// newest message seq.
func (w *Web) look(ctx context.Context, v *viewer, roomID string) (liveState, error) {
	c := w.api(v)
	st := liveState{Seq: -1}
	var inbox api.Inbox
	if err := c.do(ctx, "GET", "/api/v1/me/inbox", nil, nil, &inbox); err != nil {
		return st, err
	}
	st.Inbox = inbox.Count
	if roomID != "" {
		var msgs []api.Message
		err := c.do(ctx, "GET", "/api/v1/rooms/"+url.PathEscape(roomID)+"/messages", url.Values{"limit": {"1"}}, nil, &msgs)
		if err != nil {
			return st, err
		}
		st.Seq = 0
		if len(msgs) > 0 {
			st.Seq = msgs[0].Seq
		}
	}
	return st, nil
}

// handleEvents streams the live state of the viewer's page.
func (w *Web) handleEvents(rw http.ResponseWriter, r *http.Request, v *viewer) {
	ctx := r.Context()
	roomID := r.URL.Query().Get("room")
	var signals <-chan int64
	if w.cfg.Signals != nil {
		ch, unsubscribe := w.cfg.Signals.Subscribe()
		defer unsubscribe()
		signals = ch
	}
	last, err := w.look(ctx, v, roomID)
	if s := statusOf(err); s == http.StatusNotFound || s == http.StatusForbidden || s == http.StatusBadRequest {
		rw.WriteHeader(http.StatusNotFound)
		return
	}
	if err != nil {
		w.fail(rw, r, v, err)
		return
	}
	rc := http.NewResponseController(rw)
	h := rw.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	rw.WriteHeader(http.StatusOK)
	send := func(event string, data any) error {
		b, _ := json.Marshal(data)
		if _, err := fmt.Fprintf(rw, "event: %s\ndata: %s\n\n", event, b); err != nil {
			return err
		}
		return rc.Flush()
	}
	if send("inbox", map[string]int{"count": last.Inbox}) != nil {
		return
	}
	if roomID != "" && send("room", map[string]int64{"seq": last.Seq}) != nil {
		return
	}

	poll := w.cfg.EventPoll
	if poll <= 0 {
		poll = defaultEventPoll
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	keepAlive := time.NewTicker(eventKeepAlive)
	defer keepAlive.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-keepAlive.C:
			if _, err := fmt.Fprint(rw, ": keep-alive\n\n"); err != nil || rc.Flush() != nil {
				return
			}
			continue
		case <-signals:
			// let a burst of events settle, then look once
			timer := time.NewTimer(eventSettle)
			for settled := false; !settled; {
				select {
				case <-signals:
				case <-timer.C:
					settled = true
				case <-ctx.Done():
					timer.Stop()
					return
				}
			}
		case <-ticker.C:
		}
		// The sign-in may have ended meanwhile.
		if _, err := w.viewer(r); errors.Is(err, store.ErrNotFound) {
			_ = send("signin", map[string]string{"state": "expired"})
			return
		}
		now, err := w.look(ctx, v, roomID)
		if err != nil {
			if ctx.Err() == nil {
				w.cfg.Log.Warn("live updates: look failed", "err", err)
			}
			return
		}
		if now.Inbox != last.Inbox && send("inbox", map[string]int{"count": now.Inbox}) != nil {
			return
		}
		if roomID != "" && now.Seq != last.Seq && send("room", map[string]int64{"seq": now.Seq}) != nil {
			return
		}
		last = now
	}
}

// handleSince renders the room's messages after a seq, oldest first, for
// the page to add: the conversation's, or with thread= one thread's. They
// come from the newest page; a page further behind reloads.
func (w *Web) handleSince(rw http.ResponseWriter, r *http.Request, v *viewer) {
	ctx := r.Context()
	id := r.PathValue("id")
	q := r.URL.Query()
	after, err := strconv.ParseInt(q.Get("after"), 10, 64)
	if err != nil || after < 0 {
		rw.WriteHeader(http.StatusBadRequest)
		return
	}
	thread := q.Get("thread")
	aq := url.Values{"limit": {strconv.Itoa(historyPage)}}
	setNonEmpty(aq, "thread", thread)
	var msgs []api.Message
	base := "/api/v1/rooms/" + url.PathEscape(id)
	if err := w.api(v).do(ctx, "GET", base+"/messages", aq, nil, &msgs); err != nil {
		if s := statusOf(err); s == http.StatusNotFound || s == http.StatusForbidden || s == http.StatusBadRequest {
			rw.WriteHeader(http.StatusNotFound)
			return
		}
		w.fail(rw, r, v, err)
		return
	}
	fresh := slices.DeleteFunc(msgs, func(m api.Message) bool { return m.Seq <= after })
	if len(fresh) == historyPage {
		// more is new than one page holds
		rw.Header().Set("X-Barcamp-Reload", "1")
	}
	if thread == "" && len(fresh) > 0 && q.Get("hidden") == "" {
		// Seeing the newest messages reads the room, as loading it does; a
		// hidden page reads them through handleRead once it is shown.
		if err := w.api(v).do(ctx, "POST", base+"/read", nil, api.ReadRequest{Seq: fresh[0].Seq}, nil); err != nil {
			w.fail(rw, r, v, err)
			return
		}
	}
	slices.Reverse(fresh)
	views := v.messages(fresh)
	w.addRootExcerpts(ctx, v, views)
	prefix := "m-"
	if thread != "" {
		prefix = "t-"
	}
	w.execute(rw, r, http.StatusOK, "room", "messages", messagesCtx{Messages: views, CSRF: v.CSRF, Return: safeReturn(q.Get("return"), "/rooms/"+url.PathEscape(id)), Prefix: prefix})
}

// handleSignInState answers 204 while the sign-in lasts and 401 after, for
// a page to tell its reader before they type into a form that would fail.
func (w *Web) handleSignInState(rw http.ResponseWriter, r *http.Request) {
	if _, err := w.viewer(r); err != nil {
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	rw.WriteHeader(http.StatusNoContent)
}

// handleRead moves the viewer's read marker of a room to a message seq the
// page has shown: a page that got new messages while hidden reads them
// when it is shown again.
func (w *Web) handleRead(rw http.ResponseWriter, r *http.Request, v *viewer) {
	seq, err := strconv.ParseInt(r.PostFormValue("seq"), 10, 64)
	if err != nil || seq < 1 {
		rw.WriteHeader(http.StatusBadRequest)
		return
	}
	path := "/api/v1/rooms/" + url.PathEscape(r.PathValue("id")) + "/read"
	if err := w.api(v).do(r.Context(), "POST", path, nil, api.ReadRequest{Seq: seq}, nil); err != nil {
		if s := statusOf(err); s == http.StatusNotFound || s == http.StatusForbidden || s == http.StatusBadRequest {
			rw.WriteHeader(s)
			return
		}
		w.fail(rw, r, v, err)
		return
	}
	rw.WriteHeader(http.StatusNoContent)
}
