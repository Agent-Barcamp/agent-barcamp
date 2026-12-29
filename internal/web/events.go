package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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
// of what waits for them, for a thread's page "thread" with the thread's
// newest message seq, and for a scope's page "scope" with a version of the
// messages it lists. The page then fetches what changed as rendered HTML,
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
	// Seq is the thread's newest message seq, Version that of the scope's
	// messages.
	Seq     int64
	Version string
}

// livePage is what a page follows besides the inbox count: a thread, by
// any of its messages, or a scope.
type livePage struct {
	Thread string
	Scope  *api.Scope
}

// look reads the state a page shows.
func (w *Web) look(ctx context.Context, v *viewer, of livePage) (liveState, error) {
	c := w.api(v)
	var st liveState
	var inbox api.Inbox
	if err := c.do(ctx, "GET", "/api/v1/me/inbox", nil, nil, &inbox); err != nil {
		return st, err
	}
	st.Inbox = inbox.Count
	if of.Thread != "" {
		p, err := w.threadMessages(ctx, v, of.Thread, url.Values{"limit": {"1"}})
		if err != nil {
			return st, err
		}
		if len(p.Messages) > 0 {
			st.Seq = p.Messages[0].Seq
		}
	}
	if of.Scope != nil {
		var res api.ResponsibilityOverview
		if err := c.do(ctx, "GET", "/api/v1/responsibilities/overview", scopeQuery(*of.Scope), nil, &res); err != nil {
			return st, err
		}
		st.Version = scopeVersion(res)
	}
	return st, nil
}

// send writes what changed from last to now, all of it for the first look.
func (of livePage) send(send func(string, any) error, last *liveState, now liveState) error {
	if last == nil || now.Inbox != last.Inbox {
		if err := send("inbox", map[string]int{"count": now.Inbox}); err != nil {
			return err
		}
	}
	if of.Thread != "" && (last == nil || now.Seq != last.Seq) {
		if err := send("thread", map[string]int64{"seq": now.Seq}); err != nil {
			return err
		}
	}
	if of.Scope != nil && (last == nil || now.Version != last.Version) {
		return send("scope", map[string]string{"version": now.Version})
	}
	return nil
}

// handleEvents streams the live state of the viewer's page.
func (w *Web) handleEvents(rw http.ResponseWriter, r *http.Request, v *viewer) {
	ctx := r.Context()
	of := livePage{Thread: r.URL.Query().Get("thread")}
	if ref := r.URL.Query().Get("scope"); ref != "" {
		sc, err := api.ParseScope(ref, "")
		if err != nil {
			rw.WriteHeader(http.StatusNotFound)
			return
		}
		of.Scope = &sc
	}
	var signals <-chan int64
	if w.cfg.Signals != nil {
		ch, unsubscribe := w.cfg.Signals.Subscribe()
		defer unsubscribe()
		signals = ch
	}
	last, err := w.look(ctx, v, of)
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
	if of.send(send, nil, last) != nil {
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
		now, err := w.look(ctx, v, of)
		if err != nil {
			if ctx.Err() == nil {
				w.cfg.Log.Warn("live updates: look failed", "err", err)
			}
			return
		}
		if of.send(send, &last, now) != nil {
			return
		}
		last = now
	}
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
