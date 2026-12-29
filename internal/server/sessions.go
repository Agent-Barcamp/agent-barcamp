package server

import (
	"net/http"
	"strings"
	"time"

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
	ws, err := s.Store.GetWorkstation(r.Context(), id.WorkstationID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if req.Attributes == nil {
		req.Attributes, req.AutoJoin = s.legacyRegistration(ws, req)
	}
	attrs, err := api.NormalizeAttributes(req.Attributes)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	sess, err := s.Store.RegisterSession(r.Context(), ws, store.NewSession{
		Harness: req.Harness, HarnessSessionID: req.HarnessSessionID, Repo: req.Repo, Attributes: attrs,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	prefs, err := s.Store.GetPreferences(r.Context(), id.Person)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var refused []api.RefusedRoom
	if prefs.Chat {
		refused = s.autoJoin(r.Context(), s.reader(r.Context(), id), sess, req.AutoJoin)
	} else {
		for _, ref := range req.AutoJoin {
			refused = append(refused, api.RefusedRoom{RoomRef: ref, Code: "chat_off", Reason: chatOffReason})
		}
	}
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
	ids := make([]string, len(rooms))
	for i, room := range rooms {
		ids[i] = room.ID
	}
	warnings, err := s.recentWarnings(r.Context(), ids)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.recordStanding(r.Context(), id, sess.ID, req.Scopes, true)
	writeJSON(w, http.StatusOK, api.RegisterSessionResponse{Session: sess.Session, Rooms: rooms, Refused: refused,
		RecentWarnings: warnings, Preferences: apiPreferences(prefs)})
}

// legacyRegistration maps the request of a helper before 0.5.0, which
// sends a branch and a ticket instead of attributes, to the attributes and
// rooms it got then: the workstation's name, the branch and the ticket
// (from the branch by the task provider's pattern when not sent), and the
// rooms of the repository, the ticket and general. Accepted until 0.7.0.
func (s *Server) legacyRegistration(ws store.Workstation, req api.RegisterSessionRequest) ([]api.Attribute, []api.RoomRef) {
	ticket := req.Ticket
	if ticket == "" {
		ticket = providers.TicketFromBranch(s.Tasks, req.Branch)
	}
	attrs := []api.Attribute{
		{Name: "workstation", Label: "Workstation", Value: ws.Name},
		{Name: "branch", Label: "Branch", Value: req.Branch},
		{Name: "ticket", Label: "Ticket", Value: ticket},
	}
	return attrs, legacyRooms(req.Repo, ticket)
}

func legacyRooms(repo, ticket string) []api.RoomRef {
	return []api.RoomRef{{Kind: api.RoomRepo, Key: repo}, {Kind: api.RoomTask, Key: ticket}, {Kind: api.RoomGeneral}}
}

// legacyUpdate maps a heartbeat of a helper before 0.5.0 that reports a
// new branch or ticket: the attributes change in place, and a new ticket
// joins its room. Accepted until 0.7.0.
func (s *Server) legacyUpdate(sess store.Session, req *api.UpdateSessionRequest) {
	if req.Branch == nil && req.Ticket == nil {
		return
	}
	attrs := append([]api.Attribute(nil), sess.Attributes...)
	set := func(name, label, value string) {
		for i := range attrs {
			if attrs[i].Name == name {
				attrs[i].Value = value
				return
			}
		}
		attrs = append(attrs, api.Attribute{Name: name, Label: label, Value: value})
	}
	ticket := api.AttributeValue(attrs, "ticket")
	if req.Branch != nil {
		set("branch", "Branch", *req.Branch)
		if t := providers.TicketFromBranch(s.Tasks, *req.Branch); t != "" {
			ticket = t
		}
	}
	if req.Ticket != nil {
		ticket = *req.Ticket
	}
	if ticket != api.AttributeValue(attrs, "ticket") {
		set("ticket", "Ticket", ticket)
		req.AutoJoin = legacyRooms(sess.Repo, ticket)
	}
	req.Attributes = &attrs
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
	if req.Attributes == nil {
		s.legacyUpdate(sess, &req)
	}
	upd := store.SessionUpdate{State: req.State, Private: req.Private}
	if req.Repo != nil {
		repo := strings.Trim(strings.TrimSpace(*req.Repo), "/")
		upd.Repo = &repo
	}
	if req.Attributes != nil {
		attrs, err := api.NormalizeAttributes(*req.Attributes)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		upd.Attributes = &attrs
	}
	updated, err := s.Store.UpdateSession(r.Context(), sess.ID, upd)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if updated.EndedAt == nil && len(req.AutoJoin) > 0 {
		off, err := s.chatOff(r.Context(), id.Person)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if !off {
			s.autoJoin(r.Context(), s.reader(r.Context(), id), updated, req.AutoJoin)
		}
	}
	if updated.EndedAt == nil {
		returned := sess.EndedAt != nil || readState(sess.State, sess.LastSeen) != sess.State
		s.recordStanding(r.Context(), id, updated.ID, req.Scopes, returned)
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
	writeJSON(w, http.StatusOK, visibleSession(id, sess))
}

// readState is a session's state as read: away once a session that has not
// ended is silent for longer than the online window.
func readState(state api.SessionState, lastSeen time.Time) api.SessionState {
	if state != api.StateEnded && lastSeen.Before(time.Now().Add(-offlineAfter)) {
		return api.StateAway
	}
	return state
}

// visibleSession returns the session as the caller may see it now: someone
// other than its owner sees only the attributes visible to readers, and a
// silent session is away.
func visibleSession(id auth.Identity, sess store.Session) api.Session {
	out := sess.Session
	if !id.Owns(out.Owner.Person) {
		out.Attributes = api.ReaderAttributes(out.Attributes)
		out.SessionName = api.SessionName(out.Attributes, out.ID)
	}
	if out.State = readState(out.State, sess.LastSeen); out.State == api.StateAway {
		out.AwaySince = &sess.LastSeen
	}
	return out
}

// principal names a session, as visibleSession shows it, as an item's author.
func principal(v api.Session) api.Principal {
	return api.Principal{Person: v.Owner.Person, DisplayName: v.Owner.DisplayName, SessionID: v.ID, SessionHandle: v.SessionHandle,
		SessionName: v.SessionName, Ticket: api.Ticket(v.Attributes)}
}

// attributeParams parses the attribute=<name>=<value> query parameters.
// It answers the request itself when it returns false.
func attributeParams(w http.ResponseWriter, r *http.Request) ([]api.AttributeFilter, bool) {
	filters, err := api.ParseAttributeFilters(r.URL.Query()["attribute"])
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return nil, false
	}
	return filters, true
}

// handleSessionConfig publishes the organization's session configuration
// to helpers.
func (s *Server) handleSessionConfig(w http.ResponseWriter, _ *http.Request, _ auth.Identity) {
	writeJSON(w, http.StatusOK, s.SessionConfig)
}
