package server

import (
	"context"
	"net/http"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

func onOff(on bool) string {
	if on {
		return api.PreferenceOn
	}
	return api.PreferenceOff
}

func apiPreferences(p store.Preferences) *api.Preferences {
	return &api.Preferences{Memory: onOff(p.Memory), Chat: onOff(p.Chat)}
}

func (s *Server) handleGetPreferences(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	p, err := s.Store.GetPreferences(r.Context(), id.Person)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, apiPreferences(p))
}

// handlePutPreferences changes the caller's preferences; a field left empty
// keeps its value.
func (s *Server) handlePutPreferences(w http.ResponseWriter, r *http.Request, id auth.Identity) {
	var req api.Preferences
	if !decode(w, r, &req) {
		return
	}
	p, err := s.Store.GetPreferences(r.Context(), id.Person)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for _, f := range []struct {
		value string
		dst   *bool
	}{{req.Memory, &p.Memory}, {req.Chat, &p.Chat}} {
		switch f.value {
		case "":
		case api.PreferenceOn, api.PreferenceOff:
			*f.dst = f.value == api.PreferenceOn
		default:
			writeError(w, http.StatusBadRequest, "bad_request", "memory and chat must be on or off")
			return
		}
	}
	if err := s.Store.SetPreferences(r.Context(), id.Person, p); err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, apiPreferences(p))
}

// chatOff reports whether a person turned chat off.
func (s *Server) chatOff(ctx context.Context, person string) (bool, error) {
	p, err := s.Store.GetPreferences(ctx, person)
	return !p.Chat, err
}

const chatOffReason = "the person turned chat off (preferences): their sessions join no rooms and receive no messages"
