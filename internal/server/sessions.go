package server

import (
	"net/http"
	"strings"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/providers"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

func (s *Server) handleRegisterSession(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	if id.WorkstationID == "" {
		writeError(w, http.StatusForbidden, "forbidden", "sessions are registered with a workstation credential")
		return
	}
	var req api.RegisterSessionRequest
	if !decode(w, r, &req) {
		return
	}
	if req.Harness == "" || req.HarnessSessionID == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "harness and harness_session_id are required")
		return
	}
	req.Repo = strings.Trim(req.Repo, "/")
	if req.Ticket == "" {
		req.Ticket = providers.TicketFromBranch(s.Tasks, req.Branch)
	}
	ws, err := s.Store.GetWorkstation(r.Context(), id.WorkstationID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	sess, err := s.Store.RegisterSession(r.Context(), ws, req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.autoJoin(r.Context(), s.reader(r.Context(), id), sess)
	s.writeSessionRooms(w, r, sess)
}

func (s *Server) writeSessionRooms(w http.ResponseWriter, r *http.Request, sess store.Session) {
	stored, err := s.Store.SessionRooms(r.Context(), sess.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rooms, err := s.withOnline(r.Context(), stored)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, api.RegisterSessionResponse{Session: sess.Session, Rooms: rooms})
}

func (s *Server) handleUpdateSession(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	sess, ok := s.ownSession(w, r, id, r.PathValue("id"))
	if !ok {
		return
	}
	var req api.UpdateSessionRequest
	if !decode(w, r, &req) {
		return
	}
	if req.State != nil {
		switch *req.State {
		case api.StateIdle, api.StateBusy, api.StateEnded:
		default:
			writeError(w, http.StatusBadRequest, "bad_request", "unknown state")
			return
		}
	}
	if req.Branch != nil && req.Ticket == nil {
		if t := providers.TicketFromBranch(s.Tasks, *req.Branch); t != "" && t != sess.Ticket {
			req.Ticket = &t
		}
	}
	updated, err := s.Store.UpdateSession(r.Context(), sess.ID, req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if updated.Ticket != sess.Ticket && updated.EndedAt == nil {
		s.autoJoin(r.Context(), s.reader(r.Context(), id), updated)
	}
	writeJSON(w, http.StatusOK, updated.Session)
}

func (s *Server) handleEndSession(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	sess, ok := s.ownSession(w, r, id, r.PathValue("id"))
	if !ok {
		return
	}
	ended, err := s.Store.EndSession(r.Context(), sess.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, ended.Session)
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	sessionID := r.PathValue("id")
	if !validID(sessionID) {
		writeError(w, http.StatusNotFound, "not_found", "no such session")
		return
	}
	sess, err := s.Store.GetSession(r.Context(), sessionID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	ok, err := s.reader(r.Context(), id).session(sess)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "no such session")
		return
	}
	writeJSON(w, http.StatusOK, sess.Session)
}
