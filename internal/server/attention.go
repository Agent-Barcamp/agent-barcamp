package server

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
	"github.com/Agent-Barcamp/agent-barcamp/internal/transcript"
)

// What waits for the caller: the inbox, read markers and the activity
// feed. Each applies the permission rule to what the store selects.

const (
	// inboxCandidates bounds the questions one inbox reads before the
	// permission check.
	inboxCandidates = 200
	// activityWindow is how far back the activity feed shows ended
	// sessions.
	activityWindow = 7 * 24 * time.Hour
	// dismissedWindow is how far back the list of dismissed questions
	// goes.
	dismissedWindow = 30 * 24 * time.Hour
	// excerptRunes is the longest excerpt of an activity item, the first
	// line of its message.
	excerptRunes = 200
)

func (s *Server) registerAttentionRoutes(authed func(string, func(http.ResponseWriter, *http.Request, auth.Identity))) {
	authed("GET /api/v1/me/inbox", s.handleInbox)
	authed("POST /api/v1/me/inbox/{id}/dismiss", s.handleDismiss)
	authed("POST /api/v1/me/inbox/{id}/restore", s.handleRestore)
	authed("GET /api/v1/me/activity", s.handleActivity)
	authed("GET /api/v1/sessions/{id}/exchanges", s.handleExchanges)
	authed("POST /api/v1/rooms/{id}/read", s.handleRead)
}

func roomLink(r store.Room) *api.RoomLink {
	return &api.RoomLink{ID: r.ID, Kind: r.Kind, Key: r.Key}
}

// An empty session selects the overview of all active sessions.
type inboxScope struct {
	session   string
	dismissed bool
}

// inbox returns open questions for the selected session and held turns for its owner.
func (s *Server) inbox(ctx context.Context, id auth.Identity, scope inboxScope) ([]api.InboxItem, error) {
	now := time.Now()
	questions, err := s.Store.InboxQuestions(ctx, store.InboxFilter{
		Person: id.Person, Session: scope.session, SeenSince: now.Add(-silentSession),
		Dismissed: scope.dismissed, DismissedSince: now.Add(-dismissedWindow), Limit: inboxCandidates,
	})
	if err != nil {
		return nil, err
	}
	var held []store.HeldTurn
	if !scope.dismissed {
		if held, err = s.Store.HeldTurns(ctx, id.Person, api.MaxInbox); err != nil {
			return nil, err
		}
	}
	rd := s.reader(ctx, id)
	readable := map[string]bool{}
	items := []api.InboxItem{}
	for _, q := range questions {
		ok, seen := readable[q.Room.ID]
		if !seen {
			if ok, err = rd.room(q.Room); err != nil {
				return nil, err
			}
			readable[q.Room.ID] = ok
		}
		if !ok {
			continue
		}
		thread := q.ThreadID
		if thread == "" {
			thread = q.ID
		}
		items = append(items, api.InboxItem{ID: q.ID, Type: api.InboxQuestion, CreatedAt: q.CreatedAt, Reason: api.ReasonAskedSession,
			DismissedAt: q.DismissedAt, StoppedUntil: q.StoppedUntil, Room: roomLink(q.Room), ThreadID: thread, Author: q.Author, Body: q.Body,
			Subject: q.Subject, NeedsDecision: q.NeedsDecision,
			ToSessionID: q.ToSessionID})
	}
	for _, h := range held {
		author := api.Principal{Person: h.Session.Owner.Person, DisplayName: h.Session.Owner.DisplayName,
			SessionID: h.SessionID, SessionHandle: h.Session.SessionHandle, SessionName: h.Session.SessionName,
			Ticket: api.Ticket(h.Session.Attributes)}
		items = append(items, api.InboxItem{ID: api.HeldTurnID(h.SessionID, h.TurnSeq), Type: api.InboxHeldTurn,
			CreatedAt: h.HeldAt, Reason: api.ReasonHeld, Author: author, SessionID: h.SessionID, TurnSeq: h.TurnSeq,
			Rules: h.Rules, Findings: h.Findings})
	}
	slices.SortStableFunc(items, func(a, b api.InboxItem) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return items[:min(len(items), api.MaxInbox)], nil
}

// handleInbox optionally limits questions to one owned session.
func (s *Server) handleInbox(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	q := r.URL.Query()
	var scope inboxScope
	switch q.Get("dismissed") {
	case "", "0", "false":
	case "1", "true":
		scope.dismissed = true
	default:
		writeError(w, http.StatusBadRequest, "bad_request", "dismissed must be 1 or 0")
		return
	}
	if sessionID := q.Get("session"); sessionID != "" {
		sess, ok := s.ownSession(w, r, id, sessionID)
		if !ok {
			return
		}
		scope.session = sess.ID
	}
	items, err := s.inbox(r.Context(), id, scope)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, api.Inbox{Items: items, Count: len(items)})
}

// inboxQuestion loads a question the caller may read for dismiss and
// restore. It answers the request itself when it returns false.
func (s *Server) inboxQuestion(w http.ResponseWriter, r *http.Request, id auth.Identity) (string, bool) {
	msgID := r.PathValue("id")
	if strings.HasPrefix(msgID, "turn:") {
		writeError(w, http.StatusBadRequest, "bad_request", "a held turn leaves the inbox when it is released or deleted")
		return "", false
	}
	if !validID(msgID) {
		writeError(w, http.StatusNotFound, "not_found", "no such question")
		return "", false
	}
	ctx := r.Context()
	msg, err := s.Store.GetMessage(ctx, msgID)
	if err != nil {
		s.fail(w, r, err)
		return "", false
	}
	room, err := s.Store.GetRoom(ctx, msg.RoomID)
	if err != nil {
		s.fail(w, r, err)
		return "", false
	}
	ok, err := s.reader(ctx, id).room(room)
	if err != nil {
		s.fail(w, r, err)
		return "", false
	}
	if !ok || msg.Kind != api.KindQuestion {
		writeError(w, http.StatusNotFound, "not_found", "no such question")
		return "", false
	}
	return msgID, true
}

// handleDismiss takes a question the caller may read out of their inbox.
func (s *Server) handleDismiss(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	msgID, ok := s.inboxQuestion(w, r, id)
	if !ok {
		return
	}
	if err := s.Store.Dismiss(r.Context(), id.Person, msgID); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleRestore undoes the caller's dismissal of a question.
func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	msgID, ok := s.inboxQuestion(w, r, id)
	if !ok {
		return
	}
	if err := s.Store.Restore(r.Context(), id.Person, msgID); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleRead moves the caller's read marker of a room they may read.
func (s *Server) handleRead(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	room, ok := s.readableRoom(w, r, id, r.PathValue("id"))
	if !ok {
		return
	}
	var req api.ReadRequest
	if !decode(w, r, &req) {
		return
	}
	if req.Seq < 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "seq must be a message seq")
		return
	}
	if req.MessageID != "" {
		var (
			msg store.Message
			err = store.ErrNotFound
		)
		if validID(req.MessageID) {
			msg, err = s.Store.GetMessage(r.Context(), req.MessageID)
		}
		if errors.Is(err, store.ErrNotFound) || err == nil && msg.RoomID != room.ID {
			writeError(w, http.StatusNotFound, "not_found", "no such message in this room")
			return
		}
		if err != nil {
			s.fail(w, r, err)
			return
		}
		req.Seq = max(req.Seq, msg.Seq)
	}
	if err := s.Store.MarkRead(r.Context(), id.Person, room.ID, req.Seq); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// readableRooms returns the rooms the caller may read.
func (s *Server) readableRooms(ctx context.Context, id auth.Identity) ([]store.Room, error) {
	all, err := s.Store.ListRooms(ctx, id.Person)
	if err != nil {
		return nil, err
	}
	rd := s.reader(ctx, id)
	var repos []string
	for _, room := range all {
		if room.Kind == api.RoomRepo {
			repos = append(repos, room.Key)
		}
	}
	if err := rd.prefetch(repos); err != nil {
		return nil, err
	}
	var readable []store.Room
	for _, room := range all {
		ok, err := rd.room(room)
		if err != nil {
			return nil, err
		}
		if ok {
			readable = append(readable, room)
		}
	}
	return readable, nil
}

// handleActivity lists what happened lately where the caller may read:
// messages of their readable rooms and sessions that ended, newest first;
// with scope joined only in the caller's rooms, with type message only the
// messages.
func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	limit, ok := queryLimit(w, r, 20, 100)
	if !ok {
		return
	}
	all, ok := scopeParam(w, r)
	if !ok {
		return
	}
	messagesOnly := false
	switch r.URL.Query().Get("type") {
	case "":
	case api.ActivityMessage:
		messagesOnly = true
	default:
		writeError(w, http.StatusBadRequest, "bad_request", "type must be message")
		return
	}
	ctx := r.Context()
	rooms, err := s.scopedRooms(ctx, id, all)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	byID := map[string]store.Room{}
	ids := make([]string, len(rooms))
	for i, room := range rooms {
		byID[room.ID], ids[i] = room, room.ID
	}
	msgs, err := s.Store.RecentMessages(ctx, ids, limit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	items := []api.ActivityItem{}
	for _, m := range msgs {
		items = append(items, api.ActivityItem{Type: api.ActivityMessage, At: m.CreatedAt, Room: roomLink(byID[m.RoomID]),
			ID: m.ID, ThreadID: m.ThreadID, Kind: m.Kind, Author: m.Author, Excerpt: transcript.FirstLine(m.Body, excerptRunes), Subject: m.Subject,
			Replies: m.Replies, SessionID: m.Author.SessionID, SessionHandle: m.Author.SessionHandle, SessionName: m.Author.SessionName})
	}
	if messagesOnly {
		writeJSON(w, http.StatusOK, api.Activity{Items: items})
		return
	}
	// the joined feed shows sessions that ended in the caller's rooms
	var endedIn []string
	if !all {
		endedIn = ids
	}
	ended, err := s.Store.EndedSessions(ctx, time.Now().Add(-activityWindow), 3*limit, endedIn)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rd := s.reader(ctx, id)
	for _, sess := range ended {
		ok, err := rd.session(sess)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if !ok {
			continue
		}
		v := visibleSession(id, sess)
		items = append(items, api.ActivityItem{Type: api.ActivitySessionEnded, At: *v.EndedAt,
			Author: api.Principal{Person: v.Owner.Person, DisplayName: v.Owner.DisplayName, SessionID: v.ID, SessionHandle: v.SessionHandle, SessionName: v.SessionName,
				Ticket: api.Ticket(v.Attributes)},
			SessionID: v.ID, SessionHandle: v.SessionHandle, SessionName: v.SessionName})
	}
	slices.SortStableFunc(items, func(a, b api.ActivityItem) int { return b.At.Compare(a.At) })
	writeJSON(w, http.StatusOK, api.Activity{Items: items[:min(len(items), limit)]})
}

// withActivity adds the caller's unread counts and the time of the newest
// message to rooms and orders them by it, newest first.
func (s *Server) withActivity(ctx context.Context, id auth.Identity, rooms []api.Room) error {
	ids := make([]string, len(rooms))
	for i, r := range rooms {
		ids[i] = r.ID
	}
	acts, err := s.Store.RoomActivities(ctx, id.Person, ids)
	if err != nil {
		return err
	}
	for i := range rooms {
		a := acts[rooms[i].ID]
		rooms[i].Unread, rooms[i].LastMessageAt = a.Unread, a.LastMessageAt
	}
	slices.SortStableFunc(rooms, func(a, b api.Room) int {
		switch {
		case a.LastMessageAt == nil && b.LastMessageAt == nil:
			return 0
		case a.LastMessageAt == nil:
			return 1
		case b.LastMessageAt == nil:
			return -1
		}
		return b.LastMessageAt.Compare(*a.LastMessageAt)
	})
	return nil
}

// labelHits names the sessions that wrote search hits and their states,
// and the threads of message hits that are replies.
func (s *Server) labelHits(ctx context.Context, hits []api.SearchHit) error {
	var sessions, messages []string
	for _, h := range hits {
		if h.SessionID != "" {
			sessions = append(sessions, h.SessionID)
		}
		if h.Type == "message" {
			messages = append(messages, h.ID)
		}
	}
	if len(hits) == 0 {
		return nil
	}
	labels, err := s.Store.SessionLabels(ctx, sessions)
	if err != nil {
		return err
	}
	threads, err := s.Store.MessageThreads(ctx, messages)
	for i, h := range hits {
		label := labels[h.SessionID]
		hits[i].Owner.SessionHandle, hits[i].Owner.SessionName, hits[i].Owner.Ticket = label.Handle, label.Name, label.Ticket
		hits[i].SessionState = readState(label.State, label.LastSeen)
		if h.Type == "message" {
			hits[i].ThreadID = threads[h.ID]
		}
	}
	return err
}

// inboxCount is the caller's inbox count, for inbox.changed.
func (s *Server) inboxCount(ctx context.Context, id auth.Identity) (int, error) {
	items, err := s.inbox(ctx, id, inboxScope{})
	return len(items), err
}

func (s *Server) handleExchanges(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	sess, ok := s.ownSession(w, r, id, r.PathValue("id"))
	if !ok {
		return
	}
	rows, err := s.Store.Exchanges(r.Context(), sess.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rd := s.reader(r.Context(), id)
	var out api.Exchanges
	seen := map[string]bool{}
	readable := map[string]bool{}
	for _, row := range rows {
		allowed, checked := readable[row.Room.ID]
		if !checked {
			allowed, err = rd.room(row.Room)
			if err != nil {
				s.fail(w, r, err)
				return
			}
			readable[row.Room.ID] = allowed
		}
		if !allowed {
			continue
		}
		x := row.Item
		x.Room = *roomLink(row.Room)
		key := x.RoomID
		if x.Room.Kind == api.RoomDirect && x.PeerID != "" {
			key = x.PeerID
		}
		seen[key] = true
		if x.Waiting {
			out.Waiting++
		}
		if r.URL.Query().Get("summary") != "1" {
			out.Items = append(out.Items, x)
		}
	}
	slices.SortFunc(out.Items, func(a, b api.Exchange) int { return cmp.Compare(a.Seq, b.Seq) })
	out.Talking = len(seen)
	// Counted from the inbox, not the deliveries, which are pruned.
	items, err := s.inbox(r.Context(), id, inboxScope{session: sess.ID})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for _, it := range items {
		if it.NeedsDecision {
			out.Decisions++
		}
	}
	writeJSON(w, 200, out)
}
