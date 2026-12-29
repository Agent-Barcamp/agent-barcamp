package server

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

// urgencies applies docs/api.md's urgency rules to the open member sessions
// of a room, leaving out the author's session and sessions with urgency none:
// direct messages and mentions wake, warnings arrive at the turn boundary.
func urgencies(room store.Room, members []store.Session, msg store.Message) []api.Delivery {
	return threadUrgencies("")(room, members, msg)
}

// threadUrgencies is urgencies for a message in a thread whose root is a
// question asked by session asker (empty for none): an answer there also
// wakes the asker.
func threadUrgencies(asker string) store.DeliveryFunc {
	return func(room store.Room, members []store.Session, msg store.Message) []api.Delivery {
		return deliveries(room, members, msg, asker)
	}
}

func deliveries(room store.Room, members []store.Session, msg store.Message, asker string) []api.Delivery {
	var out []api.Delivery
	for _, m := range members {
		if m.ID == msg.Author.SessionID {
			continue
		}
		direct := room.Kind == api.RoomDirect
		u := api.UrgencyWake
		var reason api.DeliveryReason
		switch {
		case msg.Kind == api.KindAnswer && asker == m.ID:
			reason = api.ReasonAnswer
		case msg.Kind == api.KindQuestion && (direct || msg.ToSessionID == m.ID):
			reason = api.ReasonQuestion
		case slices.Contains(msg.Mentions, m.ID):
			reason = api.ReasonMention
		case direct, msg.Kind == api.KindAnswer && msg.ToSessionID == m.ID:
			reason = api.ReasonDirect
		// a warning with a scope reaches those responsible instead
		case msg.Kind == api.KindWarning && msg.Scope == nil:
			u, reason = api.UrgencyBoundary, api.ReasonWarning
		default:
			continue
		}
		out = append(out, api.Delivery{SessionID: m.ID, Urgency: u, Reason: reason})
	}
	return out
}

// directKey names the direct room of two participants independently of
// who writes first.
func directKey(a, b string) string {
	if a > b {
		a, b = b, a
	}
	return a + "|" + b
}

// expiry returns when a message posted now in a room expires. A task room's
// messages expire a retention period after it closes; until then the
// estimate assumes it closes for idleness.
func (s *Server) expiry(kind api.RoomKind, now time.Time) time.Time {
	switch kind {
	case api.RoomDirect:
		return now.Add(s.cfg.DirectRetention)
	case api.RoomTask:
		return now.Add(s.cfg.TaskIdleClose + s.cfg.TaskRetention)
	default:
		return now.Add(s.cfg.RepoRetention)
	}
}

func (s *Server) handlePostMessage(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	var req api.PostMessageRequest
	if !decode(w, r, &req) {
		return
	}
	switch req.Kind {
	case api.KindQuestion, api.KindAnswer, api.KindWarning, api.KindNote:
	default:
		writeError(w, http.StatusBadRequest, "bad_request", "kind must be question, answer, warning or note")
		return
	}
	if strings.TrimSpace(req.Body) == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "body is empty")
		return
	}
	if len(req.Body) > api.MaxMessageBody {
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf(
			"the body has %d bytes, at most 16 KiB (%d bytes) are allowed: shorten it, or post the gist and point to where the rest is",
			len(req.Body), api.MaxMessageBody))
		return
	}
	req.Subject = strings.TrimSpace(req.Subject)
	if err := api.CheckSubject(req.Subject); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if (req.RoomID == "") == (req.ToSessionID == "") {
		writeError(w, http.StatusBadRequest, "bad_request", "set exactly one of room_id and to_session_id")
		return
	}
	if len(req.Mentions) > 50 {
		writeError(w, http.StatusBadRequest, "bad_request", "at most 50 mentions")
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key) > 200 {
		writeError(w, http.StatusBadRequest, "bad_request", "Idempotency-Key is longer than 200 characters")
		return
	}

	author := api.Principal{Person: id.Person, DisplayName: id.DisplayName}
	if req.SessionID == "" {
		writeError(w, 400, "session_required", "only sessions may post")
		return
	}
	for _, mention := range req.Mentions {
		if !validID(mention) {
			writeError(w, 400, "bad_request", "mentions must be session IDs")
			return
		}
	}
	if req.Scope != nil {
		if req.Kind == api.KindAnswer || req.ToSessionID != "" {
			writeError(w, http.StatusBadRequest, "bad_request", "scope is for a question, warning or note posted to a room")
			return
		}
		scope, ok := s.scope(w, *req.Scope)
		if !ok {
			return
		}
		req.Scope = &scope
	}
	sess, ok := s.ownSession(w, r, id, req.SessionID)
	if !ok {
		return
	}
	if sess.State == api.StateEnded {
		writeError(w, 409, "session_ended", "the session is stopped")
		return
	}
	author.SessionID = sess.ID
	retry, err := s.Store.PostRetryAfter(r.Context(), sess.ID, s.postRate, time.Minute)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if retry > 0 {
		secs := int(math.Ceil(retry.Seconds()))
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeError(w, http.StatusTooManyRequests, "rate_limited", fmt.Sprintf(
			"this session posted %d messages in the last minute, the most it may: retry in %d seconds", s.postRate, secs))
		return
	}

	var room store.Room
	if req.RoomID != "" {
		var ok bool
		if room, ok = s.readableRoom(w, r, id, req.RoomID); !ok {
			return
		}
		if room.Kind == api.RoomDirect && (room.DirectPerson != "" || !slices.Contains(strings.Split(room.Key, "|"), "session:"+author.SessionID)) {
			writeError(w, 403, "forbidden", "only participating sessions may post here")
			return
		}
	} else {
		var ok bool
		if room, ok = s.directRoom(w, r, id, author, req.ToSessionID); !ok {
			return
		}
	}

	asker := ""
	if req.ThreadID != "" {
		root, ok := s.threadRoot(w, r, room, req)
		if !ok {
			return
		}
		req.ThreadID = root.ID
		if root.Kind == api.KindQuestion && root.Author.SessionID != author.SessionID {
			asker = root.Author.SessionID
		}
	}

	if req.NeedsDecision && (req.Kind != api.KindQuestion || room.Kind != api.RoomDirect &&
		!slices.ContainsFunc(req.Mentions, func(m string) bool { return m != author.SessionID })) {
		writeError(w, http.StatusBadRequest, "bad_request",
			"needs_decision is only for a question to a session, or one that mentions a session: nobody else has a person to decide")
		return
	}

	post := store.NewMessage{
		RoomID: room.ID, Author: author, Kind: req.Kind, Body: req.Body, ThreadID: req.ThreadID,
		Subject: req.Subject, NeedsDecision: req.NeedsDecision,
		Mentions: req.Mentions, ToSessionID: req.ToSessionID, ExpiresAt: s.expiry(room.Kind, time.Now()),
		IdempotencyKey: key,
	}
	var reach *api.ScopeReach
	if req.Scope != nil {
		if reach, ok = s.addressScope(w, r, id, room, &post, sess.Repo, *req.Scope); !ok {
			return
		}
	}
	msg, existing, err := s.Store.PostMessage(r.Context(), post, threadUrgencies(asker))
	if errors.Is(err, store.ErrRoomClosed) {
		writeError(w, http.StatusConflict, "room_closed", "the room is closed")
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !existing {
		s.Metrics.messagesPosted.Inc()
	}
	// a repeated key may come without the scope the first had
	if msg.Waits && len(msg.ScopedTo) == 0 && reach != nil {
		var reached *api.ReachedSession
		if !existing {
			// a session may have come to hold the scope while the message was
			// stored, too late to be reached and too early to find it
			reached, err = s.handOut(r.Context(), s.reader(r.Context(), id), store.RoomMessage{Message: msg, Room: room}, "")
			if err != nil {
				s.Log.Warn("post: handing out", "err", err)
			}
		}
		if reached != nil {
			reach.Sessions, reach.NobodyResponsible = []api.ReachedSession{*reached}, false
		} else {
			reach.Waiting = true
		}
	}
	if msg.Kind == api.KindQuestion {
		// the message is posted: a failure here must not make the client retry
		if reach, err = s.reachStopped(r.Context(), id, msg, reach); err != nil {
			s.Log.Warn("post: stopped sessions", "err", err)
		}
	}
	writeJSON(w, http.StatusOK, api.PostMessageResponse{Message: msg.Message, Reach: reach})
}

// threadRoot returns the root of the thread a post replies to: the message
// thread_id names, or the root of its thread when that message is itself a
// reply, as threads do not nest. It answers the request itself when it
// returns false.
func (s *Server) threadRoot(w http.ResponseWriter, r *http.Request, room store.Room, req api.PostMessageRequest) (store.Message, bool) {
	var parent store.Message
	err := store.ErrNotFound
	if validID(req.ThreadID) {
		parent, err = s.Store.GetMessage(r.Context(), req.ThreadID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.fail(w, r, err)
			return store.Message{}, false
		}
	}
	if err != nil || parent.RoomID != room.ID {
		msg := "thread_id is not a message of this room"
		if req.ToSessionID != "" {
			msg += ": to answer in a room's thread, post to that room (room_id) and mention the asking session instead of to_session_id"
		}
		writeError(w, http.StatusBadRequest, "bad_request", msg)
		return store.Message{}, false
	}
	if parent.ThreadID == "" {
		return parent, true
	}
	root, err := s.Store.GetMessage(r.Context(), parent.ThreadID)
	if errors.Is(err, store.ErrNotFound) {
		// the root was deleted: its replies stay one thread
		root, err = store.Message{Message: api.Message{ID: parent.ThreadID, RoomID: room.ID}}, nil
	}
	if err != nil {
		s.fail(w, r, err)
		return store.Message{}, false
	}
	return root, true
}

// directRoom returns the direct room between the author session and a target session the author may read.
func (s *Server) directRoom(w http.ResponseWriter, r *http.Request, id auth.Identity, author api.Principal, target string) (store.Room, bool) {
	if !validID(target) {
		writeError(w, http.StatusNotFound, "not_found", "no such session")
		return store.Room{}, false
	}
	sess, err := s.Store.GetSession(r.Context(), target)
	if err != nil {
		s.fail(w, r, err)
		return store.Room{}, false
	}
	ok, err := s.reader(r.Context(), id).session(sess)
	if err != nil {
		s.fail(w, r, err)
		return store.Room{}, false
	}
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "no such session")
		return store.Room{}, false
	}
	if sess.ID == author.SessionID {
		writeError(w, http.StatusBadRequest, "bad_request", "a session cannot message itself")
		return store.Room{}, false
	}
	if off, err := s.chatOff(r.Context(), sess.Owner.Person); err != nil || off {
		if err != nil {
			s.fail(w, r, err)
		} else {
			writeError(w, http.StatusConflict, "chat_off", "the session's person turned chat off: it receives no messages")
		}
		return store.Room{}, false
	}
	room, err := s.Store.EnsureDirectRoom(r.Context(), directKey("session:"+author.SessionID, "session:"+sess.ID), "", author.SessionID, sess.ID)
	if err != nil {
		s.fail(w, r, err)
		return store.Room{}, false
	}
	return room, true
}

// readableMessage loads a message the caller may read, and its room. To
// everybody else it does not exist, which missing says. It answers the
// request itself when it returns false.
func (s *Server) readableMessage(w http.ResponseWriter, r *http.Request, id auth.Identity, msgID, missing string) (
	store.Message, store.Room, bool) {
	var room store.Room
	msg, err := store.Message{}, store.ErrNotFound
	if validID(msgID) {
		msg, err = s.Store.GetMessage(r.Context(), msgID)
	}
	if err == nil {
		room, err = s.Store.GetRoom(r.Context(), msg.RoomID)
	}
	ok := false
	if err == nil {
		ok, err = s.reader(r.Context(), id).room(room)
	}
	switch {
	case ok && err == nil:
		return msg, room, true
	case err != nil && !errors.Is(err, store.ErrNotFound):
		s.fail(w, r, err)
	default:
		writeError(w, http.StatusNotFound, "not_found", missing)
	}
	return msg, room, false
}

// handleGetMessage answers a message to whoever may read its room, and 404
// to everybody else.
func (s *Server) handleGetMessage(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	msg, room, ok := s.readableMessage(w, r, id, r.PathValue("id"), "no such message")
	if !ok {
		return
	}
	ctx := r.Context()
	var err error
	out := api.MessageLookup{Message: msg.Message, Room: roomLink(room)}
	if msg.NeedsDecision {
		if out.DecisionPending, err = s.Store.DecisionPending(ctx, msg.ID); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	if sessionID := r.URL.Query().Get("session"); sessionID != "" && msg.Kind == api.KindQuestion {
		if out.StoppedUntil, err = s.stoppedUntil(ctx, id, sessionID, room, msg); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	if msg.ThreadID != "" {
		root, err := s.Store.GetMessage(ctx, msg.ThreadID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.fail(w, r, err)
			return
		}
		if err == nil {
			out.ThreadRoot = &root.Message
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// stoppedUntil is when the session came back from the stop during which the
// question was sent to it. Only its own person learns that; for anybody
// else, and for a question to others, it is nil.
func (s *Server) stoppedUntil(ctx context.Context, id auth.Identity, sessionID string, room store.Room, msg store.Message) (*time.Time, error) {
	asked := msg.ToSessionID == sessionID || slices.Contains(msg.Mentions, sessionID) || slices.Contains(msg.ScopedTo, sessionID) ||
		room.Kind == api.RoomDirect && slices.Contains(strings.Split(room.Key, "|"), "session:"+sessionID)
	if !validID(sessionID) || msg.Author.SessionID == sessionID || !asked {
		return nil, nil
	}
	sess, err := s.Store.GetSession(ctx, sessionID)
	if errors.Is(err, store.ErrNotFound) || err == nil && !ownsSession(id, sess) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.Store.StoppedUntil(ctx, sessionID, msg.CreatedAt)
}

// reachStopped adds to a question's reach the sessions it names that are
// stopped, so that the asker does not wait for them. Sessions the asker may
// not read are left out.
func (s *Server) reachStopped(ctx context.Context, id auth.Identity, msg store.Message, reach *api.ScopeReach) (*api.ScopeReach, error) {
	rd := s.reader(ctx, id)
	for _, target := range append(slices.Clone(msg.Mentions), msg.ToSessionID) {
		if !validID(target) || target == msg.Author.SessionID || reach != nil &&
			slices.ContainsFunc(reach.Stopped, func(r api.ReachedSession) bool { return r.SessionID == target }) {
			continue
		}
		sess, err := s.Store.GetSession(ctx, target)
		if errors.Is(err, store.ErrNotFound) || err == nil && sess.EndedAt == nil {
			continue
		}
		if err != nil {
			return reach, err
		}
		ok, err := rd.session(sess)
		if err != nil {
			return reach, err
		}
		if !ok {
			continue
		}
		if reach == nil {
			reach = &api.ScopeReach{}
		}
		reach.Stopped = append(reach.Stopped, api.ReachedSession{Principal: holder(sess), StoppedSince: sess.EndedAt})
	}
	return reach, nil
}

func (s *Server) handleDeleteMessage(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	msgID := r.PathValue("id")
	if !validID(msgID) {
		writeError(w, http.StatusNotFound, "not_found", "no such message")
		return
	}
	msg, err := s.Store.GetMessage(r.Context(), msgID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// The author's sessions act as the author's person, so the person check
	// covers them. What an in-cluster agent wrote belongs to its team.
	if !id.Owns(msg.Author.Person) && !s.isAdmin(id) {
		writeError(w, http.StatusForbidden, "forbidden", "only the author or an administrator deletes a message")
		return
	}
	if err := s.Store.DeleteMessage(r.Context(), msgID, id.Person); err != nil {
		s.fail(w, r, err)
		return
	}
	s.Metrics.messagesDeleted.Inc()
	s.wakeRetraction()
	w.WriteHeader(http.StatusNoContent)
}
