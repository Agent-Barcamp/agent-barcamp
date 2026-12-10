package server

import (
	"errors"
	"net/http"
	"strings"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

// handleEnrol enrols a workstation for the person of an OIDC access token
// (or of a development token with --dev-auth) and returns its credential
// once.
func (s *Server) handleEnrol(w http.ResponseWriter, r *http.Request) {
	token, ok := auth.BearerToken(r.Header.Get("Authorization"))
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "an OIDC access token is required")
		return
	}
	var claims auth.Claims
	if dev, isDev := auth.ParseDevToken(token); isDev && s.cfg.DevAuth {
		claims = dev
	} else if s.Enrolment != nil {
		c, err := s.Enrolment.Verify(r.Context(), token)
		if err != nil {
			if errors.Is(err, auth.ErrUnauthenticated) {
				writeError(w, http.StatusUnauthorized, "unauthorized", err.Error())
				return
			}
			s.fail(w, r, err)
			return
		}
		claims = c
	} else {
		writeError(w, http.StatusUnauthorized, "unauthorized", "enrolment is not configured")
		return
	}

	if strings.HasPrefix(claims.Person, auth.TeamPrefix) {
		writeError(w, http.StatusUnauthorized, "unauthorized", "subjects starting with "+auth.TeamPrefix+" are reserved for teams")
		return
	}
	var req api.EnrolWorkstationRequest
	if !decode(w, r, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || len(req.Name) > 100 {
		writeError(w, http.StatusBadRequest, "bad_request", "name must have 1 to 100 characters")
		return
	}
	// The helper hands over its refresh token so the server can keep the
	// person's groups fresh; without a sealer nothing is stored.
	var refreshToken string
	if req.RefreshToken != "" && s.Sealer != nil {
		refreshToken = s.Sealer.Seal([]byte(req.RefreshToken), auth.PurposeRefreshToken)
	}
	credential, hash := auth.NewCredential()
	ws, err := s.Store.CreateWorkstation(r.Context(), store.NewWorkstation{
		Person: claims.Person, DisplayName: claims.DisplayName, Groups: claims.Groups,
		Name: req.Name, CredentialHash: hash, Replace: req.Replace, RefreshToken: refreshToken,
	})
	if errors.Is(err, store.ErrNameTaken) {
		writeError(w, http.StatusConflict, "name_taken", "another of your workstations has this name; set replace to take it over")
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, api.EnrolWorkstationResponse{WorkstationID: ws.ID, Credential: credential})
}

func (s *Server) handleListWorkstations(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	list, err := s.Store.ListWorkstations(r.Context(), id.Person)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := make([]api.Workstation, 0, len(list))
	for _, ws := range list {
		out = append(out, api.Workstation{ID: ws.ID, Name: ws.Name, CreatedAt: ws.CreatedAt, LastSeenAt: ws.LastSeenAt})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleRevokeWorkstation(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	wsID := r.PathValue("id")
	if !validID(wsID) {
		writeError(w, http.StatusNotFound, "not_found", "no such workstation")
		return
	}
	ws, err := s.Store.GetWorkstation(r.Context(), wsID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if ws.Person != id.Person && !s.isAdmin(id) {
		writeError(w, http.StatusForbidden, "forbidden", "only its person or an administrator revokes a workstation")
		return
	}
	if err := s.Store.RevokeWorkstation(r.Context(), wsID); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
