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
		resp, err := a.RegisterSession(r.Context(), req, strings.HasPrefix(r.UserAgent(), hookAgent))
		switch {
		case errors.Is(err, errBarcampOff):
			writeError(w, 503, "barcamp_off", err.Error())
		case errors.Is(err, errNotEnrolled):
			writeError(w, 503, "not_enrolled", err.Error())
		case errors.Is(err, errStaleSession):
			writeError(w, 409, "session_ended", err.Error())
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
		var s api.HelperSession
		var ok bool
		if dir := q.Get("cwd"); dir != "" {
			s, ok = a.ResolveDir(dir)
		} else {
			s, ok = a.Resolve(q.Get("harness_session_id"), q.Get("inbox_socket"), pids)
		}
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
	mux.HandleFunc("POST /v1/sessions/{hsid}/prompt", session(func(w http.ResponseWriter, r *http.Request, hsid string) bool {
		resp, err := a.Prompt(r.Context(), hsid)
		if errors.Is(err, errUnknownSession) {
			return false
		}
		writeJSON(w, 200, resp)
		return true
	}))
	mux.HandleFunc("POST /v1/sessions/{hsid}/touch", session(func(w http.ResponseWriter, r *http.Request, hsid string) bool {
		var req api.HelperTouchRequest
		if err := readJSON(r, &req); err != nil {
			writeError(w, 400, "bad_request", err.Error())
			return true
		}
		resp, err := a.Touch(r.Context(), hsid, req)
		if errors.Is(err, errUnknownSession) {
			return false
		}
		writeJSON(w, 200, resp)
		return true
	}))
	mux.HandleFunc("POST /v1/sessions/{hsid}/scopes", session(func(w http.ResponseWriter, r *http.Request, hsid string) bool {
		var req api.HelperScopesRequest
		if err := readJSON(r, &req); err != nil || len(req.Scopes) > api.MaxScopes {
			writeError(w, 400, "bad_request", "name at most 50 scopes")
			return true
		}
		resp, err := a.ResolveScopes(r.Context(), hsid, req)
		if errors.Is(err, errUnknownSession) {
			return false
		}
		writeJSON(w, 200, resp)
		return true
	}))
	mux.HandleFunc("POST /v1/sessions/{hsid}/working-on", session(func(w http.ResponseWriter, r *http.Request, hsid string) bool {
		var req api.HelperWorkingOnRequest
		if err := readJSON(r, &req); err != nil {
			writeError(w, 400, "bad_request", err.Error())
			return true
		}
		text, err := a.SetWorkingOn(r.Context(), hsid, req.Text)
		var tooLong tooLongError
		switch {
		case errors.Is(err, errUnknownSession):
			return false
		case errors.As(err, &tooLong):
			writeError(w, 400, "too_long", err.Error())
			return true
		case errors.Is(err, errPrivateSession):
			writeError(w, 409, "private", err.Error())
			return true
		}
		writeJSON(w, 200, api.HelperWorkingOnResponse{Text: text})
		return true
	}))
	mux.HandleFunc("GET /v1/sessions/{hsid}/claims", session(func(w http.ResponseWriter, _ *http.Request, hsid string) bool {
		claims, err := a.ToolClaims(hsid)
		if err != nil {
			return false
		}
		writeJSON(w, 200, api.HelperClaims{Claims: claims})
		return true
	}))
	mux.HandleFunc("PUT /v1/sessions/{hsid}/claims", session(func(w http.ResponseWriter, r *http.Request, hsid string) bool {
		var req api.HelperClaims
		if err := readJSON(r, &req); err != nil {
			writeError(w, 400, "bad_request", err.Error())
			return true
		}
		if a.SetToolClaims(hsid, req.Claims) != nil {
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
	mux.HandleFunc("POST /v1/enrol", func(w http.ResponseWriter, r *http.Request) {
		var req api.HelperEnrolRequest
		if err := readJSON(r, &req); err != nil {
			writeError(w, 400, "bad_request", err.Error())
			return
		}
		st, started, err := a.StartEnrol(req)
		var elsewhere *enrolledElsewhereError
		switch {
		case errors.Is(err, errBadServerURL):
			writeError(w, 400, "bad_request", err.Error())
		case errors.Is(err, errNoServer):
			writeError(w, 400, "no_server", err.Error())
		case errors.Is(err, errEnrolRunning):
			writeError(w, 409, "enrolling", err.Error())
		case errors.As(err, &elsewhere):
			writeError(w, 409, "enrolled_elsewhere", err.Error())
		case err != nil:
			writeError(w, 500, "internal", err.Error())
		case started:
			writeJSON(w, 202, st)
		default:
			writeJSON(w, 200, st)
		}
	})
	// the opt-out commands changed the switches: read them now
	mux.HandleFunc("POST /v1/preferences/refresh", func(w http.ResponseWriter, r *http.Request) {
		if c := a.serverClient(); c != nil {
			a.refreshPreferences(r.Context(), c)
		}
		select {
		case a.beatNow <- struct{}{}:
		default:
		}
		writeJSON(w, 200, a.Status(""))
	})
	mux.HandleFunc("GET /v1/enrol", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, a.EnrolStatus())
	})
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, a.Status(r.URL.Query().Get("harness_session_id")))
	})
	mux.HandleFunc("POST /v1/shutdown", func(w http.ResponseWriter, r *http.Request) {
		var req api.HelperShutdownRequest
		if err := readJSON(r, &req); err != nil {
			writeError(w, 400, "bad_request", err.Error())
			return
		}
		if !a.HandOver(req.Version) {
			writeError(w, 409, "not_older", "this helper is not older than "+req.Version)
			return
		}
		w.WriteHeader(202)
	})
	mux.HandleFunc("POST /v1/sessions/{hsid}/checkpoint", session(func(w http.ResponseWriter, r *http.Request, hsid string) bool {
		if !a.Checkpoint(hsid) {
			return false
		}
		w.WriteHeader(204)
		return true
	}))
	turn := func(f func(hsid string, seq int64) error) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			seq, err := strconv.ParseInt(r.PathValue("seq"), 10, 64)
			if err != nil || seq <= 0 {
				writeError(w, 400, "bad_request", "turn_seq must be a positive number")
				return
			}
			writeTurnResult(w, f(r.PathValue("hsid"), seq))
		}
	}
	mux.HandleFunc("POST /v1/turns/{hsid}/{seq}/hold", turn(a.HoldTurn))
	mux.HandleFunc("DELETE /v1/turns/{hsid}/{seq}/hold", turn(a.ReleaseTurn))
	mux.HandleFunc("DELETE /v1/turns/{hsid}/{seq}", func(w http.ResponseWriter, r *http.Request) {
		turn(func(hsid string, seq int64) error {
			found := false
			err := a.DeleteTurns(r.Context(), hsid, func(t *memTurn) bool {
				found = found || t.Seq == seq
				return t.Seq == seq
			})
			if err == nil && !found {
				return errTurnUnknown
			}
			return err
		})(w, r)
	})
	mux.HandleFunc("GET /v1/turns/{hsid}", session(func(w http.ResponseWriter, r *http.Request, hsid string) bool {
		turns, ok := a.Turns(hsid)
		if !ok {
			return false
		}
		writeJSON(w, 200, turns)
		return true
	}))
	mux.HandleFunc("DELETE /v1/turns/{hsid}", func(w http.ResponseWriter, r *http.Request) {
		since, err := time.Parse(time.RFC3339, r.URL.Query().Get("since"))
		if err != nil {
			writeError(w, 400, "bad_request", "since must be an RFC 3339 time")
			return
		}
		writeTurnResult(w, a.DeleteTurns(r.Context(), r.PathValue("hsid"), func(t *memTurn) bool { return !t.At.Before(since) }))
	})
	mux.HandleFunc("DELETE /v1/sessions/{hsid}/transcript", func(w http.ResponseWriter, r *http.Request) {
		hsid := r.PathValue("hsid")
		serverID, ok := a.serverIDOf(hsid)
		if !ok {
			writeTurnResult(w, errUnknownSession)
			return
		}
		a.dropAllTurns(hsid)
		if serverID == "" {
			w.WriteHeader(204) // never registered, so nothing on the server
			return
		}
		a.forwardTo(w, r, "/api/v1/sessions/"+url.PathEscape(serverID)+"/transcript")
	})

	// server API pass-through, under the workstation credential
	for _, route := range []string{
		"GET /v1/rooms",
		"GET /v1/search",
		"GET /v1/rooms/{id}/messages",
		"GET /v1/rooms/{id}/presence",
		"POST /v1/messages",
		"GET /v1/messages/{id}",
		"GET /v1/messages/{id}/thread",
		"GET /v1/presence",
		"DELETE /v1/messages/{id}",
		"GET /v1/sessions/{id}",
		"GET /v1/sessions",
		"GET /v1/sessions/{id}/exchanges",
		"GET /v1/sessions/{id}/turns",
		"GET /v1/sessions/{id}/summary",
		// declared responsibilities, by server session id, and the lookup
		"GET /v1/sessions/{id}/responsibilities",
		"POST /v1/sessions/{id}/responsibilities",
		"DELETE /v1/sessions/{id}/responsibilities/{rid}",
		"GET /v1/responsibilities",
		// held turns of any of the person's sessions, by server session id
		"POST /v1/sessions/{id}/turns/{seq}/release",
		"DELETE /v1/sessions/{id}/turns/{seq}",
		"POST /v1/rooms/join",
		"POST /v1/rooms/{id}/leave",
	} {
		mux.HandleFunc(route, a.forward)
	}
	// the person's own views: /v1/<name> is the server's /api/v1/me/<name>
	for _, route := range []string{
		"GET /v1/inbox",
		"POST /v1/inbox/{id}/dismiss",
		"POST /v1/inbox/{id}/restore",
		"GET /v1/activity",
	} {
		mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			a.forwardTo(w, r, "/api/v1/me"+strings.TrimPrefix(r.URL.EscapedPath(), "/v1"))
		})
	}
	return mux
}

// writeTurnResult answers a turn operation.
func writeTurnResult(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		w.WriteHeader(204)
	case errors.Is(err, errUnknownSession):
		writeError(w, 404, "not_found", "unknown session")
	case errors.Is(err, errTurnUnknown):
		writeError(w, 404, "not_found", err.Error())
	case errors.Is(err, errTurnUploading):
		writeError(w, 409, "uploading", err.Error())
	case errors.Is(err, errTurnSent):
		writeError(w, 409, "uploaded", err.Error())
	case errors.Is(err, errTurnNotHeld):
		writeError(w, 409, "not_held", err.Error())
	case errors.Is(err, errNotEnrolled):
		writeError(w, 503, "not_enrolled", err.Error())
	default:
		writeError(w, 502, "server_error", err.Error())
	}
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
	// the helper's own parameter of GET /v1/messages/{id}: whose delivery to add
	query := r.URL.Query()
	hsid := query.Get("harness_session_id")
	if r.Pattern == "GET /v1/messages/{id}" && hsid != "" {
		query.Del("harness_session_id")
		// the server marks what was sent while this session was stopped
		if id, ok := a.serverIDOf(hsid); ok && id != "" {
			query.Set("session", id)
		}
		r.URL.RawQuery = query.Encode()
	} else {
		hsid = ""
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
	answer := io.Reader(resp.Body)
	if resp.StatusCode/100 == 2 {
		switch {
		case hsid != "":
			data, err := io.ReadAll(resp.Body)
			if err != nil {
				writeError(w, 502, "server_unreachable", err.Error())
				return
			}
			answer = bytes.NewReader(a.withDelivery(data, r.PathValue("id"), hsid))
		case r.URL.Path == "/v1/rooms/join":
			data, err := io.ReadAll(resp.Body)
			if err != nil {
				writeError(w, 502, "server_unreachable", err.Error())
				return
			}
			var jr api.JoinRoomRequest
			var room api.Room
			if json.Unmarshal(body, &jr) == nil && json.Unmarshal(data, &room) == nil && room.ID != "" {
				a.noteJoined(jr.SessionID, room)
			}
			answer = bytes.NewReader(data)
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
	// passed on as it arrives: the turns of a long session are large
	if _, err := io.Copy(w, answer); err != nil && r.Context().Err() == nil {
		a.log.Printf("passing on the answer to %s %s: %v", r.Method, r.URL.Path, err)
		panic(http.ErrAbortHandler) // the caller must not take a cut answer for a whole one
	}
}
