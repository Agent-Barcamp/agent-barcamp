package server

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
	"github.com/Agent-Barcamp/agent-barcamp/internal/transcript"
)

// handleListRooms lists the rooms the caller may read, with what they have
// not read, the most recently active first.
func (s *Server) handleListRooms(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	readable, err := s.readableRooms(r.Context(), id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rooms, err := s.withOnline(r.Context(), readable)
	if err == nil {
		err = s.withActivity(r.Context(), id, rooms)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, rooms)
}

func (s *Server) handleJoin(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	var req api.JoinRoomRequest
	if !decode(w, r, &req) {
		return
	}
	req.Key = strings.TrimSpace(req.Key)
	switch req.Kind {
	case api.RoomRepo:
		req.Key = strings.Trim(req.Key, "/")
	case api.RoomGeneral:
		if req.Key == "" {
			req.Key = s.cfg.GeneralRoom
		}
	}
	if (req.Kind != api.RoomRepo && req.Kind != api.RoomTask && req.Kind != api.RoomGeneral) || req.Key == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "kind must be repo, task or general, and key is required")
		return
	}
	sess, ok := s.ownSession(w, r, id, req.SessionID)
	if !ok {
		return
	}
	if sess.EndedAt != nil {
		writeError(w, http.StatusConflict, "session_ended", "the session has ended")
		return
	}
	room, err := s.joinRoom(r.Context(), s.reader(r.Context(), id), sess, req.Kind, req.Key)
	if err != nil {
		if status, code, reason, ok := s.joinRefusal(req.Kind, req.Key, err); ok {
			writeError(w, status, code, reason)
			return
		}
		s.fail(w, r, err)
		return
	}
	rooms, err := s.withOnline(r.Context(), []store.Room{room})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, rooms[0])
}

func (s *Server) handleLeave(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	var req api.LeaveRoomRequest
	if !decode(w, r, &req) {
		return
	}
	roomID := r.PathValue("id")
	if !validID(roomID) {
		writeError(w, http.StatusNotFound, "not_found", "no such room")
		return
	}
	sess, ok := s.ownSession(w, r, id, req.SessionID)
	if !ok {
		return
	}
	if err := s.Store.Leave(r.Context(), roomID, sess.ID); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// readableRoom loads a room the caller may read. It answers the request
// itself when it returns false.
func (s *Server) readableRoom(w http.ResponseWriter, r *http.Request, id auth.Identity, roomID string) (store.Room, bool) {
	if !validID(roomID) {
		writeError(w, http.StatusNotFound, "not_found", "no such room")
		return store.Room{}, false
	}
	room, err := s.Store.GetRoom(r.Context(), roomID)
	if err != nil {
		s.fail(w, r, err)
		return store.Room{}, false
	}
	ok, err := s.reader(r.Context(), id).room(room)
	if err != nil {
		s.fail(w, r, err)
		return store.Room{}, false
	}
	if !ok {
		writeError(w, http.StatusForbidden, "forbidden", "you may not read this room")
		return store.Room{}, false
	}
	return room, true
}

func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	room, ok := s.readableRoom(w, r, id, r.PathValue("id"))
	if !ok {
		return
	}
	limit, ok := pageLimit(w, r)
	if !ok {
		return
	}
	before, ok := beforeSeq(w, r)
	if !ok {
		return
	}
	format := r.URL.Query().Get("format")
	if format != "" && format != "page" {
		writeError(w, http.StatusBadRequest, "bad_request", "format must be page or empty")
		return
	}
	var (
		msgs []store.Message
		err  error
	)
	if thread := r.URL.Query().Get("thread"); thread != "" {
		if !validID(thread) {
			writeError(w, http.StatusBadRequest, "bad_request", "thread must be a message id")
			return
		}
		msgs, err = s.Store.ListThreadMessages(r.Context(), room.ID, thread, before, limit)
	} else {
		msgs, err = s.Store.ListMessages(r.Context(), room.ID, before, limit)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	page := historyPage(apiMessages(msgs), maxHistoryBytes)
	if format == "page" {
		writeJSON(w, http.StatusOK, page)
		return
	}
	if page.Truncated {
		w.Header().Set("Barcamp-Truncated", "true")
		w.Header().Set("Barcamp-Next-Before", strconv.FormatInt(page.NextBefore, 10))
	}
	writeJSON(w, http.StatusOK, page.Messages)
}

// historyPage keeps the newest messages whose JSON fits into limit bytes.
// The newest message always stays, its body cut to fit when it alone is
// too long.
func historyPage(msgs []api.Message, limit int) api.MessagePage {
	page := api.MessagePage{Messages: []api.Message{}}
	size := 0
	for i, m := range msgs {
		n := jsonSize(m)
		if size+n > limit {
			if i == 0 {
				over := n - limit
				m.Body, _ = transcript.Cut(m.Body, max(len(m.Body)-over-32, 0)) // 32: room for "truncated":true
				m.Truncated = true
				page.Messages = append(page.Messages, m)
			}
			page.Truncated = true
			page.NextBefore = page.Messages[len(page.Messages)-1].Seq
			return page
		}
		size += n
		page.Messages = append(page.Messages, m)
	}
	return page
}

// jsonSize is the length of v in JSON.
func jsonSize(v any) int {
	data, _ := json.Marshal(v)
	return len(data)
}

func (s *Server) handlePresence(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	room, ok := s.readableRoom(w, r, id, r.PathValue("id"))
	if !ok {
		return
	}
	members, err := s.Store.Members(r.Context(), room.ID, time.Now().Add(-offlineAfter))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := make([]api.Presence, len(members))
	for i, m := range members {
		out[i] = api.Presence{Session: visibleSession(id, m), LastSeen: m.LastSeen}
	}
	writeJSON(w, http.StatusOK, out)
}
