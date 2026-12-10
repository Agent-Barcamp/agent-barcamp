package server

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

func (s *Server) handleListRooms(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	all, err := s.Store.ListRooms(r.Context(), id.Person)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rd := s.reader(r.Context(), id)
	var repos []string
	for _, room := range all {
		if room.Kind == api.RoomRepo {
			repos = append(repos, room.Key)
		}
	}
	if err := rd.prefetch(repos); err != nil {
		s.fail(w, r, err)
		return
	}
	var readable []store.Room
	for _, room := range all {
		ok, err := rd.room(room)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if ok {
			readable = append(readable, room)
		}
	}
	rooms, err := s.withOnline(r.Context(), readable)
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
	switch {
	case errors.Is(err, errForbidden):
		writeError(w, http.StatusForbidden, "forbidden", "you may not read this "+string(req.Kind))
	case errors.Is(err, errUnknown):
		writeError(w, http.StatusNotFound, "not_found", "the provider does not know this "+string(req.Kind))
	case errors.Is(err, store.ErrRoomLimit):
		writeError(w, http.StatusTooManyRequests, "room_limit",
			"the session joined "+strconv.Itoa(s.cfg.RoomLimit)+" repo and task rooms; leave one first")
	case errors.Is(err, store.ErrRoomClosed):
		writeError(w, http.StatusConflict, "room_closed", "the ticket is done and its room closed")
	case err != nil:
		s.fail(w, r, err)
	default:
		rooms, err := s.withOnline(r.Context(), []store.Room{room})
		if err != nil {
			s.fail(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, rooms[0])
	}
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
	q := r.URL.Query()
	limit := 50
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "bad_request", "limit must be a positive number")
			return
		}
		limit = min(n, 200)
	}
	var before int64
	if v := q.Get("before"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "bad_request", "before must be a message seq")
			return
		}
		before = n
	}
	msgs, err := s.Store.ListMessages(r.Context(), room.ID, before, limit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := make([]api.Message, len(msgs))
	for i, m := range msgs {
		out[i] = m.Message
	}
	writeJSON(w, http.StatusOK, out)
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
		out[i] = m.Presence()
	}
	writeJSON(w, http.StatusOK, out)
}
