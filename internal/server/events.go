package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

// eventPage is how many events one catch-up query reads.
const eventPage = 500

// handleEvents streams the events of every session of the calling
// workstation as Server-Sent Events.
//
// Order of work: subscribe to the fan-out first, then re-send unacknowledged
// deliveries, then replay from Last-Event-ID, then follow signals. Every
// signal triggers a catch-up read by seq, so an event committed while the
// stream starts is never lost.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	if id.WorkstationID == "" {
		writeError(w, http.StatusForbidden, "forbidden", "the event stream needs a workstation credential")
		return
	}
	ctx := r.Context()
	var after int64
	resume := false
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "bad_request", "Last-Event-ID must be an event seq")
			return
		}
		expired, err := s.Store.CursorExpired(ctx, n, eventReplay)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if expired {
			writeError(w, http.StatusGone, "cursor_expired", "events after this id are no longer kept; start without an id")
			return
		}
		after, resume = n, true
	}

	signals, unsubscribe := s.Fanout.Subscribe()
	defer unsubscribe()
	s.Metrics.streams.Inc()
	defer s.Metrics.streams.Dec()

	if !resume {
		var err error
		if after, err = s.Store.MaxEventSeq(ctx); err != nil {
			s.fail(w, r, err)
			return
		}
	}

	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if err := rc.Flush(); err != nil {
		return
	}

	write := func(ev api.Event, withID bool) error {
		if ev.Type == api.EventInboxChanged {
			// The count is the inbox as the stream's person may see it now.
			n, err := s.inboxCount(ctx, id)
			if err != nil {
				return err
			}
			ev.Count = &n
		}
		data, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		if withID {
			if _, err := fmt.Fprintf(w, "id: %d\n", ev.Seq); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, data); err != nil {
			return err
		}
		s.Metrics.eventsSent.Inc()
		return nil
	}

	// Unacknowledged wake deliveries up to the cursor are re-sent without an
	// id, so the client's Last-Event-ID does not move backwards. Later ones
	// arrive with the replay. A client without a cursor may have seen nothing
	// yet, so it also gets those for the next turn boundary; one with a cursor
	// holds them until then.
	unacked, err := s.Store.Unacked(ctx, id.WorkstationID, after, !resume)
	if err != nil {
		s.Log.Error("event stream: unacknowledged deliveries", "err", err)
		return
	}
	for _, ev := range unacked {
		if err := write(ev, false); err != nil {
			return
		}
	}

	catchUp := func() error {
		for {
			// Every event up to the current maximum has committed or will
			// never exist, because inserts are serialized by seq.
			upTo, err := s.Store.MaxEventSeq(ctx)
			if err != nil {
				return err
			}
			if upTo <= after {
				return nil
			}
			events, err := s.Store.EventsFor(ctx, id.WorkstationID, after, upTo, eventPage)
			if err != nil {
				return err
			}
			for _, ev := range events {
				if err := write(ev, true); err != nil {
					return err
				}
			}
			if len(events) < eventPage {
				after = upTo
			} else {
				after = events[len(events)-1].Seq
			}
			if err := rc.Flush(); err != nil {
				return err
			}
			if len(events) < eventPage {
				return nil
			}
		}
	}
	if err := catchUp(); err != nil {
		s.logStreamEnd(ctx.Err(), err)
		return
	}

	ticker := time.NewTicker(s.keepAlive)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-signals:
			if err := catchUp(); err != nil {
				s.logStreamEnd(ctx.Err(), err)
				return
			}
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": keep-alive\n\n"); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		}
	}
}

func (s *Server) logStreamEnd(ctxErr, err error) {
	if ctxErr == nil {
		s.Log.Warn("event stream ended", "err", err)
	}
}

func (s *Server) handleAck(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	var req api.AckDeliveryRequest
	if !decode(w, r, &req) {
		return
	}
	sess, ok := s.ownSession(w, r, id, req.SessionID)
	if !ok {
		return
	}
	if !validID(req.MessageID) {
		writeError(w, http.StatusNotFound, "not_found", "no such delivery")
		return
	}
	if err := s.Store.Ack(r.Context(), req.MessageID, sess.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "no such delivery")
			return
		}
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
