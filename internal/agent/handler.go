package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, api.Error{Code: code, Message: msg})
}

func readJSON(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(v)
}

// Handler serves the helper API of docs/api.md.
func (a *Agent) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		var req api.HelperRegisterRequest
		if err := readJSON(r, &req); err != nil {
			writeError(w, 400, "bad_request", err.Error())
			return
		}
		resp, err := a.RegisterSession(r.Context(), req)
		switch {
		case errors.Is(err, errNotEnrolled):
			writeError(w, 503, "not_enrolled", err.Error())
		case errors.Is(err, errNotRegistered):
			// kept locally; the heartbeat registers it once the server answers
			writeJSON(w, 202, resp)
		case err != nil:
			writeError(w, 400, "bad_request", err.Error())
		default:
			writeJSON(w, 200, resp)
		}
	})
	mux.HandleFunc("GET /v1/sessions/resolve", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var pids []int
		for _, p := range strings.Split(q.Get("pids"), ",") {
			if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil {
				pids = append(pids, n)
			}
		}
		s, ok := a.Resolve(q.Get("harness_session_id"), q.Get("inbox_socket"), pids)
		if !ok {
			writeError(w, 404, "not_found", "no session of this helper matches the caller")
			return
		}
		writeJSON(w, 200, s)
	})
	session := func(f func(w http.ResponseWriter, r *http.Request, hsid string) bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !f(w, r, r.PathValue("hsid")) {
				writeError(w, 404, "not_found", "unknown session")
			}
		}
	}
	mux.HandleFunc("POST /v1/sessions/{hsid}/stop", session(func(w http.ResponseWriter, r *http.Request, hsid string) bool {
		if !a.MarkStopped(hsid) {
			return false
		}
		w.WriteHeader(204)
		return true
	}))
	mux.HandleFunc("POST /v1/sessions/{hsid}/end", session(func(w http.ResponseWriter, r *http.Request, hsid string) bool {
		if !a.EndSession(hsid) {
			return false
		}
		w.WriteHeader(204)
		return true
	}))
	mux.HandleFunc("POST /v1/sessions/{hsid}/state", session(func(w http.ResponseWriter, r *http.Request, hsid string) bool {
		var req api.HelperStateRequest
		if err := readJSON(r, &req); err != nil || (req.State != api.StateIdle && req.State != api.StateBusy) {
			writeError(w, 400, "bad_request", "state must be idle or busy")
			return true
		}
		if !a.SetState(hsid, req.State) {
			return false
		}
		w.WriteHeader(204)
		return true
	}))
	mux.HandleFunc("POST /v1/sessions/{hsid}/boundary", session(func(w http.ResponseWriter, r *http.Request, hsid string) bool {
		var req api.HelperBoundaryRequest
		if err := readJSON(r, &req); err != nil {
			writeError(w, 400, "bad_request", err.Error())
			return true
		}
		resp, err := a.TakeAtBoundary(hsid, req.Event)
		if errors.Is(err, errUnknownSession) {
			return false
		}
		if err != nil {
			writeError(w, 400, "bad_request", err.Error())
			return true
		}
		writeJSON(w, 200, resp)
		return true
	}))
	mux.HandleFunc("POST /v1/sessions/{hsid}/private", session(func(w http.ResponseWriter, r *http.Request, hsid string) bool {
		var req api.HelperPrivateRequest
		if err := readJSON(r, &req); err != nil {
			writeError(w, 400, "bad_request", err.Error())
			return true
		}
		err := a.SetPrivate(r.Context(), hsid, req.Private)
		if errors.Is(err, errUnknownSession) {
			return false
		}
		if err != nil {
			writeError(w, 502, "server_error", err.Error())
			return true
		}
		w.WriteHeader(204)
		return true
	}))
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, a.Status(r.URL.Query().Get("harness_session_id")))
	})
	memoryOff := func(w http.ResponseWriter, r *http.Request) {
		writeError(w, 501, "memory_off", "session memory capture is not available in this helper version")
	}
	// memory capture comes later: no turn is captured yet, so there is
	// nothing to hold, release or delete one by one
	mux.HandleFunc("POST /v1/turns/{hsid}/{seq}/hold", memoryOff)
	mux.HandleFunc("DELETE /v1/turns/{hsid}/{seq}/hold", memoryOff)
	mux.HandleFunc("DELETE /v1/turns/{hsid}/{seq}", memoryOff)
	mux.HandleFunc("GET /v1/turns/{hsid}", session(func(w http.ResponseWriter, r *http.Request, hsid string) bool {
		if _, ok := a.serverIDOf(hsid); !ok {
			return false
		}
		writeJSON(w, 200, []api.HelperTurn{})
		return true
	}))
	mux.HandleFunc("DELETE /v1/turns/{hsid}", session(func(w http.ResponseWriter, r *http.Request, hsid string) bool {
		if _, err := time.Parse(time.RFC3339, r.URL.Query().Get("since")); err != nil {
			writeError(w, 400, "bad_request", "since must be an RFC 3339 time")
			return true
		}
		if _, ok := a.serverIDOf(hsid); !ok {
			return false
		}
		// nothing captured here and nothing uploaded by this helper version
		w.WriteHeader(204)
		return true
	}))
	mux.HandleFunc("DELETE /v1/sessions/{hsid}/transcript", session(func(w http.ResponseWriter, r *http.Request, hsid string) bool {
		serverID, ok := a.serverIDOf(hsid)
		if !ok {
			return false
		}
		if serverID == "" {
			w.WriteHeader(204) // never registered, so nothing on the server
			return true
		}
		a.forwardTo(w, r, "/api/v1/sessions/"+url.PathEscape(serverID)+"/transcript")
		return true
	}))

	// server API pass-through, under the workstation credential
	for _, route := range []string{
		"GET /v1/rooms",
		"GET /v1/search",
		"GET /v1/rooms/{id}/messages",
		"GET /v1/rooms/{id}/presence",
		"POST /v1/messages",
		"DELETE /v1/messages/{id}",
		"POST /v1/rooms/join",
		"POST /v1/rooms/{id}/leave",
	} {
		mux.HandleFunc(route, a.forward)
	}
	return mux
}

// forward sends a helper API request to the server API and copies the
// answer back; joins and leaves also update the session's room list.
func (a *Agent) forward(w http.ResponseWriter, r *http.Request) {
	a.forwardTo(w, r, "/api"+r.URL.Path)
}

// forwardTo sends the request to path on the server.
func (a *Agent) forwardTo(w http.ResponseWriter, r *http.Request, path string) {
	c := a.serverClient()
	if c == nil {
		writeError(w, 503, "not_enrolled", errNotEnrolled.Error())
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		writeError(w, 400, "bad_request", err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	target := strings.TrimRight(c.BaseURL, "/") + path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, target, bytes.NewReader(body))
	if err != nil {
		writeError(w, 400, "bad_request", err.Error())
		return
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/json")
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if k := r.Header.Get("Idempotency-Key"); k != "" {
		req.Header.Set("Idempotency-Key", k)
	}
	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		writeError(w, 502, "server_unreachable", err.Error())
		return
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode/100 == 2 {
		switch {
		case r.URL.Path == "/v1/rooms/join":
			var jr api.JoinRoomRequest
			var room api.Room
			if json.Unmarshal(body, &jr) == nil && json.Unmarshal(answer, &room) == nil && room.ID != "" {
				a.noteJoined(jr.SessionID, room)
			}
		case strings.HasSuffix(r.URL.Path, "/leave"):
			var lr api.LeaveRoomRequest
			if json.Unmarshal(body, &lr) == nil {
				a.noteLeft(lr.SessionID, r.PathValue("id"))
			}
		}
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(answer)
}
