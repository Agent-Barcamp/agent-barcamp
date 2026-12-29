// Package fake is an in-memory fake of the Agent Barcamp server API for
// tests of the helper, the MCP server and other clients. It implements the
// endpoints of docs/api.md that workstations use, with the delivery rules of
// the real server, and lets a test drop streams, expire cursors and post as
// other sessions.
package fake

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// Server is the fake. Its exported methods are safe for concurrent use.
type Server struct {
	URL string
	srv *httptest.Server

	mu            sync.Mutex
	config        api.ServerConfig
	sessionConfig api.SessionConfig
	devAuth       bool
	oidcTokens    map[string]string // access token -> person
	enrolRefresh  string            // refresh token of the last enrolment
	workstations  map[string]*workstation
	credentials   map[string]string // credential -> workstation id
	sessions      map[string]*api.Session
	sessionWS     map[string]string // session id -> workstation id
	rooms         map[string]*api.Room
	roomKeys      map[string]string          // kind/key -> room id
	members       map[string]map[string]bool // room id -> session ids
	messages      map[string]*api.Message
	events        []api.Event
	seq           int64
	replayFloor   int64
	idempotency   map[string]api.Message
	acks          []api.AckDeliveryRequest
	acked         map[string]bool // message|session
	updates       map[string]int  // session id -> PATCH count
	subs          map[*subscriber]struct{}
	connects      int
	lastEventIDs  []string
	next          int
	notify        chan struct{}

	transcriptDeletes []string
	turns             map[string]map[int64]*api.UploadTurnRequest // session id -> turn seq -> turn
	uploads           []TurnUpload
	turnDeletes       []TurnUpload
	uploadFailure     int
	uploadHook        func(n int) int // answers the nth turn PUT with a status; 0 accepts it
	uploadAttempts    int
	maxTurnSize       int64
	turnsAnswer       []byte
	quarantined       map[string]bool // session id/turn seq
	heldAt            map[string]time.Time

	dismissed   map[string]map[string]time.Time // person -> inbox item id -> dismissal
	askedTo     map[string]string               // message id -> to_session_id
	inboxCounts map[string]int                  // person -> inbox size last told
	inboxPerson map[int64]string                // inbox.changed seq -> its person
	inboxReads  int

	stoppedUntil map[string]time.Time // session id -> when it came back
}

// SetStoppedUntil answers message lookups for the session as for a message
// sent while it was stopped.
func (s *Server) SetStoppedUntil(sessionID string, t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stoppedUntil[sessionID] = t
}

// TurnUpload records one PUT or DELETE of a turn.
type TurnUpload struct {
	SessionID string
	TurnSeq   int64
	Entries   int
}

// FailUploads makes PUT and DELETE of turns answer status; 0 restores
// normal answers.
func (s *Server) FailUploads(status int) { s.mu.Lock(); s.uploadFailure = status; s.mu.Unlock() }

// OnUpload calls hook before each PUT of a turn, counted from 1, without
// the server's lock; a status other than 0 refuses the upload with it.
func (s *Server) OnUpload(hook func(n int) int) { s.mu.Lock(); s.uploadHook = hook; s.mu.Unlock() }

// LimitTurnSize refuses turn uploads with a larger body, as the real
// server's --max-turn-size; 0 accepts every size.
func (s *Server) LimitTurnSize(bytes int64) { s.mu.Lock(); s.maxTurnSize = bytes; s.mu.Unlock() }

// AnswerTurns makes reads of a session's turns answer body as it is.
func (s *Server) AnswerTurns(body []byte) { s.mu.Lock(); s.turnsAnswer = body; s.mu.Unlock() }

// Uploads returns every accepted turn upload in order.
func (s *Server) Uploads() []TurnUpload {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.uploads)
}

// TurnDeletes returns every accepted turn deletion in order.
func (s *Server) TurnDeletes() []TurnUpload {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.turnDeletes)
}

// Turns returns a session's stored turns, oldest first, with their entries
// merged by key as the real server does.
func (s *Server) Turns(sessionID string) []api.UploadTurnRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turnsLocked(sessionID)
}

func (s *Server) turnsLocked(sessionID string) []api.UploadTurnRequest {
	out := []api.UploadTurnRequest{}
	for _, t := range s.turns[sessionID] {
		c := *t
		c.Entries = slices.Clone(t.Entries)
		c.Repos = slices.Clone(t.Repos)
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TurnSeq < out[j].TurnSeq })
	return out
}

// Quarantine marks a turn as quarantined by the server's second scan and
// tells the owner's helpers.
func (s *Server) Quarantine(sessionID string, turnSeq int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := sessionID + "/" + strconv.FormatInt(turnSeq, 10)
	s.quarantined[key] = true
	s.heldAt[key] = time.Now().UTC()
	s.emitLocked(api.Event{Type: api.EventTurnQuarantined, At: time.Now().UTC(), SessionID: sessionID, TurnSeq: turnSeq})
}

// DeleteTurn deletes a turn, or with turnSeq 0 the whole transcript, as the
// owner in the web UI would, and tells the owner's helpers.
func (s *Server) DeleteTurn(sessionID string, turnSeq int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if turnSeq == 0 {
		delete(s.turns, sessionID)
	} else {
		delete(s.turns[sessionID], turnSeq)
	}
	s.emitLocked(api.Event{Type: api.EventTurnDeleted, At: time.Now().UTC(), SessionID: sessionID, TurnSeq: turnSeq})
}

// TranscriptDeletes returns the sessions whose transcript was deleted.
func (s *Server) TranscriptDeletes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.transcriptDeletes)
}

type workstation struct {
	id, name, person string
	created          time.Time
}

type subscriber struct {
	ws     string
	cancel chan struct{}
}

// New starts a fake server with dev auth on; it stops when the test ends.
func New(t testing.TB) *Server {
	s := &Server{
		devAuth:      true,
		oidcTokens:   map[string]string{},
		workstations: map[string]*workstation{},
		credentials:  map[string]string{},
		sessions:     map[string]*api.Session{},
		sessionWS:    map[string]string{},
		rooms:        map[string]*api.Room{},
		roomKeys:     map[string]string{},
		members:      map[string]map[string]bool{},
		messages:     map[string]*api.Message{},
		idempotency:  map[string]api.Message{},
		acked:        map[string]bool{},
		updates:      map[string]int{},
		turns:        map[string]map[int64]*api.UploadTurnRequest{},
		quarantined:  map[string]bool{},
		heldAt:       map[string]time.Time{},
		dismissed:    map[string]map[string]time.Time{},
		askedTo:      map[string]string{},
		inboxCounts:  map[string]int{},
		inboxPerson:  map[int64]string{},
		stoppedUntil: map[string]time.Time{},
		subs:         map[*subscriber]struct{}{},
		notify:       make(chan struct{}),
	}
	s.srv = httptest.NewServer(s.handler())
	s.URL = s.srv.URL
	t.Cleanup(func() {
		s.DropStreams()
		s.srv.Close()
	})
	return s
}

// SetConfig sets what GET /api/v1/config answers.
func (s *Server) SetConfig(c api.ServerConfig) { s.mu.Lock(); s.config = c; s.mu.Unlock() }

// SetSessionConfig sets the session configuration the server publishes.
func (s *Server) SetSessionConfig(c api.SessionConfig) {
	s.mu.Lock()
	s.sessionConfig = c
	s.mu.Unlock()
}

// AddOIDCToken makes token an access token of person for enrolment.
func (s *Server) AddOIDCToken(token, person string) {
	s.mu.Lock()
	s.oidcTokens[token] = person
	s.mu.Unlock()
}

// EnrolRefreshToken returns the refresh token the last enrolment carried.
func (s *Server) EnrolRefreshToken() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enrolRefresh
}

// Enrol enrols a workstation directly and returns its credential.
func (s *Server) Enrol(person, name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, cred := s.enrolLocked(person, name)
	return cred
}

func (s *Server) enrolLocked(person, name string) (string, string) {
	id := s.id("ws")
	cred := s.id("cred")
	s.workstations[id] = &workstation{id: id, name: name, person: person, created: time.Now()}
	s.credentials[cred] = id
	return id, cred
}

func (s *Server) id(prefix string) string {
	s.next++
	return fmt.Sprintf("%s-%d", prefix, s.next)
}

// AddSession registers a session of another workstation of person, so a
// test can post as it.
func (s *Server) AddSession(person string, harness api.Harness, repo string) api.Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	wsID, _ := s.enrolLocked(person, "other-"+person)
	sess, _ := s.registerLocked(wsID, api.RegisterSessionRequest{Harness: harness, HarnessSessionID: s.id("hs"), Repo: repo,
		Attributes: []api.Attribute{}, AutoJoin: []api.RoomRef{{Kind: api.RoomRepo, Key: repo}, {Kind: api.RoomGeneral}}})
	return sess.Session
}

// Post posts a message as author, as if author's client had posted it.
func (s *Server) Post(author api.Principal, req api.PostMessageRequest) api.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	if req.SessionID != "" {
		author.SessionID = req.SessionID
	}
	m, _ := s.postLocked(author, req)
	return m
}

// Retract deletes a message as an administrator would.
func (s *Server) Retract(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retractLocked(id)
}

// DropStreams closes every open event stream.
func (s *Server) DropStreams() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range s.subs {
		close(sub.cancel)
		delete(s.subs, sub)
	}
}

// ExpireCursors makes every cursor before seq answer 410 cursor_expired.
func (s *Server) ExpireCursors(seq int64) { s.mu.Lock(); s.replayFloor = seq; s.mu.Unlock() }

// Seq returns the newest event sequence number.
func (s *Server) Seq() int64 { s.mu.Lock(); defer s.mu.Unlock(); return s.seq }

// Acks returns the delivery acknowledgements received so far.
func (s *Server) Acks() []api.AckDeliveryRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.acks)
}

// Session returns a session by id.
func (s *Server) Session(id string) (api.Session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[id]
	if !ok {
		return api.Session{}, false
	}
	return *sess, true
}

// Sessions returns every session.
func (s *Server) Sessions() []api.Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []api.Session
	for _, sess := range s.sessions {
		out = append(out, *sess)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Updates returns how many PATCH requests a session received.
func (s *Server) Updates(sessionID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updates[sessionID]
}

// Connects returns how many event streams were opened.
func (s *Server) Connects() int { s.mu.Lock(); defer s.mu.Unlock(); return s.connects }

// LastEventIDs returns the Last-Event-ID header of every stream request.
func (s *Server) LastEventIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.lastEventIDs)
}

// SessionRooms returns the rooms a session joined, as kind and key.
func (s *Server) SessionRooms(sessionID string) []api.RoomRef {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []api.RoomRef
	for roomID, m := range s.members {
		if _, ok := m[sessionID]; ok {
			room := s.rooms[roomID]
			out = append(out, api.RoomRef{Kind: room.Kind, Key: room.Key})
		}
	}
	return out
}

// Members returns the session ids joined to a room.
func (s *Server) Members(roomID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for id := range s.members[roomID] {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// --- HTTP --------------------------------------------------------------------

type caller struct {
	person string
	ws     string // empty for a person
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, api.Error{Code: code, Message: msg})
}

func (s *Server) authLocked(r *http.Request) (caller, bool) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return caller{}, false
	}
	if id, ok := s.credentials[token]; ok {
		return caller{person: s.workstations[id].person, ws: id}, true
	}
	if person, ok := s.oidcTokens[token]; ok {
		return caller{person: person}, true
	}
	if person, ok := strings.CutPrefix(token, "dev:"); ok && s.devAuth && person != "" {
		return caller{person: person}, true
	}
	return caller{}, false
}

func (s *Server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/config", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		writeJSON(w, 200, s.config)
	})
	mux.HandleFunc("GET /api/v1/events", s.serveEvents)
	mux.HandleFunc("/api/v1/", func(w http.ResponseWriter, r *http.Request) {
		if status := s.callUploadHook(r); status != 0 {
			writeError(w, status, "unavailable", "this upload fails on purpose")
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		c, ok := s.authLocked(r)
		if !ok {
			writeError(w, 401, "unauthenticated", "no valid credential")
			return
		}
		s.route(w, r, c)
	})
	return mux
}

func (s *Server) callUploadHook(r *http.Request) int {
	if r.Method != "PUT" || !strings.Contains(r.URL.Path, "/turns/") {
		return 0
	}
	s.mu.Lock()
	s.uploadAttempts++
	hook, n := s.uploadHook, s.uploadAttempts
	s.mu.Unlock()
	if hook == nil {
		return 0
	}
	return hook(n)
}

func decode(r *http.Request, v any) error { return json.NewDecoder(r.Body).Decode(v) }

func (s *Server) route(w http.ResponseWriter, r *http.Request, c caller) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v1")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case r.Method == "POST" && path == "/workstations":
		var req api.EnrolWorkstationRequest
		if decode(r, &req) != nil || req.Name == "" {
			writeError(w, 400, "bad_request", "name required")
			return
		}
		for id, ws := range s.workstations {
			if ws.person == c.person && ws.name == req.Name {
				if !req.Replace {
					writeError(w, 409, "name_taken", "name held by another workstation")
					return
				}
				delete(s.workstations, id)
				for cred, wid := range s.credentials {
					if wid == id {
						delete(s.credentials, cred)
					}
				}
			}
		}
		s.enrolRefresh = req.RefreshToken
		id, cred := s.enrolLocked(c.person, req.Name)
		writeJSON(w, 200, api.EnrolWorkstationResponse{WorkstationID: id, Credential: cred})
	case r.Method == "GET" && path == "/session-config":
		writeJSON(w, 200, s.sessionConfig)
	case r.Method == "GET" && path == "/workstations":
		var out []api.Workstation
		for _, ws := range s.workstations {
			if ws.person == c.person {
				out = append(out, api.Workstation{ID: ws.id, Name: ws.name, CreatedAt: ws.created})
			}
		}
		writeJSON(w, 200, out)
	case r.Method == "POST" && path == "/sessions":
		if c.ws == "" {
			writeError(w, 403, "forbidden", "workstation credential required")
			return
		}
		var req api.RegisterSessionRequest
		if decode(r, &req) != nil || req.HarnessSessionID == "" {
			writeError(w, 400, "bad_request", "harness_session_id required")
			return
		}
		resp, _ := s.registerLocked(c.ws, req)
		writeJSON(w, 200, resp)
	case len(parts) == 2 && parts[0] == "sessions" && (r.Method == "PATCH" || r.Method == "GET"):
		sess, ok := s.sessions[parts[1]]
		if !ok {
			writeError(w, 404, "not_found", "no such session")
			return
		}
		if r.Method == "PATCH" {
			var req api.UpdateSessionRequest
			if decode(r, &req) != nil {
				writeError(w, 400, "bad_request", "bad body")
				return
			}
			s.updates[sess.ID]++
			if req.State != nil {
				sess.State = *req.State
			}
			if req.Private != nil {
				sess.Private = *req.Private
			}
			if req.Attributes != nil {
				sess.Attributes = *req.Attributes
			}
			if req.Repo != nil {
				sess.Repo = *req.Repo
			}
			s.joinAllLocked(sess.ID, req.AutoJoin)
		}
		writeJSON(w, 200, sess)
	case len(parts) == 3 && parts[0] == "sessions" && parts[2] == "end" && r.Method == "POST":
		sess, ok := s.sessions[parts[1]]
		if !ok {
			writeError(w, 404, "not_found", "no such session")
			return
		}
		now := time.Now()
		sess.State, sess.EndedAt = api.StateEnded, &now
		for _, m := range s.members {
			delete(m, sess.ID)
		}
		writeJSON(w, 200, sess)
	case r.Method == "GET" && path == "/rooms":
		out := []api.Room{}
		for _, room := range s.rooms {
			out = append(out, s.roomLocked(room.ID))
		}
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		writeJSON(w, 200, out)
	case r.Method == "POST" && path == "/rooms/join":
		var req api.JoinRoomRequest
		if decode(r, &req) != nil || req.Key == "" {
			writeError(w, 400, "bad_request", "kind and key required")
			return
		}
		if _, ok := s.sessions[req.SessionID]; !ok {
			writeError(w, 404, "not_found", "no such session")
			return
		}
		if strings.HasPrefix(req.Key, "forbidden") {
			writeError(w, 403, "forbidden", "no read access")
			return
		}
		id := s.joinLocked(req.SessionID, req.Kind, req.Key)
		writeJSON(w, 200, s.roomLocked(id))
	case len(parts) == 3 && parts[0] == "rooms" && parts[2] == "leave" && r.Method == "POST":
		var req api.LeaveRoomRequest
		_ = decode(r, &req)
		delete(s.members[parts[1]], req.SessionID)
		w.WriteHeader(204)
	case len(parts) == 3 && parts[0] == "rooms" && parts[2] == "messages" && r.Method == "GET":
		q := r.URL.Query()
		thread := q.Get("thread")
		page := s.pageLocked(q, func(m *api.Message) bool {
			return m.RoomID == parts[1] && (thread == "" || m.ID == thread || m.ThreadID == thread)
		})
		if q.Get("format") == "page" {
			writeJSON(w, 200, page)
			return
		}
		writeJSON(w, 200, page.Messages)
	case len(parts) == 2 && parts[0] == "messages" && r.Method == "GET":
		m, ok := s.messages[parts[1]]
		if !ok {
			writeError(w, 404, "not_found", "no such message")
			return
		}
		room := s.rooms[m.RoomID]
		out := api.MessageLookup{Message: *m, Room: &api.RoomLink{ID: room.ID, Kind: room.Kind, Key: room.Key}}
		if room.Kind == api.RoomDirect {
			for _, id := range strings.Split(room.Key, "|") {
				if sess, ok := s.sessions[id]; ok {
					out.Between = append(out.Between, api.Principal{Person: sess.Owner.Person, DisplayName: sess.Owner.DisplayName,
						SessionID: sess.ID, SessionHandle: sess.SessionHandle, SessionName: sess.SessionName})
				}
			}
		}
		if root, ok := s.messages[m.ThreadID]; ok {
			out.ThreadRoot = root
		}
		if until, ok := s.stoppedUntil[r.URL.Query().Get("session")]; ok {
			out.StoppedUntil = &until
		}
		writeJSON(w, 200, out)
	case len(parts) == 3 && parts[0] == "rooms" && parts[2] == "presence" && r.Method == "GET":
		out := []api.Presence{}
		for id := range s.members[parts[1]] {
			out = append(out, api.Presence{Session: *s.sessions[id], LastSeen: time.Now()})
		}
		writeJSON(w, 200, out)
	case len(parts) == 3 && parts[0] == "messages" && parts[2] == "thread" && r.Method == "GET":
		s.threadLocked(w, r, c, parts[1])
	case r.Method == "GET" && path == "/presence":
		s.presenceLocked(w, r)
	case r.Method == "POST" && path == "/messages":
		var req api.PostMessageRequest
		if decode(r, &req) != nil || req.Body == "" {
			writeError(w, 400, "bad_request", "body required")
			return
		}
		if req.RoomID != "" && req.ToSessionID != "" ||
			req.RoomID == "" && (req.Scope != nil) == (req.ToSessionID != "" || req.ThreadID != "") {
			writeError(w, 400, "bad_request", "set exactly one of scope, to_session_id and thread_id, or thread_id with to_session_id")
			return
		}
		if req.Scope != nil && (req.Kind == api.KindAnswer || req.ToSessionID != "") {
			writeError(w, 400, "bad_request", "scope is for a question, warning or note")
			return
		}
		if req.Scope != nil && strings.HasPrefix(req.Scope.Repo+req.Scope.Key, "forbidden") {
			writeError(w, 403, "forbidden", "no read access")
			return
		}
		if req.RoomID == "" && req.ToSessionID == "" {
			for _, mention := range req.Mentions {
				if _, ok := s.sessions[mention]; !ok {
					writeError(w, 404, "not_found", "no session "+mention)
					return
				}
			}
		}
		if key := r.Header.Get("Idempotency-Key"); key != "" {
			if m, ok := s.idempotency[key]; ok {
				writeJSON(w, 200, m)
				return
			}
		}
		author := api.Principal{Person: c.person}
		if req.SessionID == "" {
			writeError(w, 400, "session_required", "only sessions may post")
			return
		}
		{
			if s.sessionWS[req.SessionID] != c.ws {
				writeError(w, 403, "forbidden", "not your session")
				return
			}
			author.SessionID = req.SessionID
		}
		m, err := s.postLocked(author, req)
		if err != nil {
			writeError(w, 404, "not_found", err.Error())
			return
		}
		if key := r.Header.Get("Idempotency-Key"); key != "" {
			s.idempotency[key] = m
		}
		writeJSON(w, 200, m)
	case len(parts) == 2 && parts[0] == "messages" && r.Method == "DELETE":
		m, ok := s.messages[parts[1]]
		if !ok {
			writeError(w, 404, "not_found", "no such message")
			return
		}
		if m.Author.Person != c.person {
			writeError(w, 403, "forbidden", "not yours")
			return
		}
		s.retractLocked(parts[1])
		w.WriteHeader(204)
	case len(parts) >= 2 && parts[0] == "me" && parts[1] == "inbox":
		s.serveInboxLocked(w, r, c, parts)
	case r.Method == "GET" && path == "/search":
		writeError(w, 501, "not_implemented", "search is not implemented yet")
	case len(parts) == 3 && parts[0] == "sessions" && parts[2] == "transcript" && r.Method == "DELETE":
		if _, ok := s.sessions[parts[1]]; !ok {
			writeError(w, 404, "not_found", "no such session")
			return
		}
		s.transcriptDeletes = append(s.transcriptDeletes, parts[1])
		delete(s.turns, parts[1])
		w.WriteHeader(204)
	case len(parts) == 3 && parts[0] == "sessions" && parts[2] == "turns" && r.Method == "GET":
		if _, ok := s.sessions[parts[1]]; !ok {
			writeError(w, 404, "not_found", "no such session")
			return
		}
		if s.turnsAnswer != nil {
			_, _ = w.Write(s.turnsAnswer)
			return
		}
		writeJSON(w, 200, s.turnsLocked(parts[1]))
	case len(parts) == 5 && parts[0] == "sessions" && parts[2] == "turns" && parts[4] == "release" && r.Method == "POST":
		seq, _ := strconv.ParseInt(parts[3], 10, 64)
		key := parts[1] + "/" + parts[3]
		if !s.quarantined[key] {
			writeError(w, 409, "not_quarantined", "the turn is not quarantined")
			return
		}
		delete(s.quarantined, key)
		s.emitLocked(api.Event{Type: api.EventTurnReleased, At: time.Now().UTC(), SessionID: parts[1], TurnSeq: seq})
		w.WriteHeader(204)
	case len(parts) == 4 && parts[0] == "sessions" && parts[2] == "turns" && (r.Method == "PUT" || r.Method == "DELETE"):
		s.turnLocked(w, r, c, parts[1], parts[3])
	case r.Method == "POST" && path == "/deliveries":
		var ack api.AckDeliveryRequest
		if decode(r, &ack) != nil {
			writeError(w, 400, "bad_request", "bad body")
			return
		}
		s.acks = append(s.acks, ack)
		if _, ok := s.messages[ack.MessageID]; !ok {
			writeError(w, 404, "not_found", "no such delivery")
			return
		}
		s.acked[ack.MessageID+"|"+ack.SessionID] = true
		w.WriteHeader(204)
	default:
		writeError(w, 404, "not_found", r.Method+" "+path)
	}
}

func (s *Server) turnLocked(w http.ResponseWriter, r *http.Request, c caller, sessionID, seqText string) {
	seq, err := strconv.ParseInt(seqText, 10, 64)
	if err != nil || seq <= 0 {
		writeError(w, 400, "bad_request", "bad turn_seq")
		return
	}
	if _, ok := s.sessions[sessionID]; !ok {
		writeError(w, 404, "not_found", "no such session")
		return
	}
	if s.sessionWS[sessionID] != c.ws {
		writeError(w, 403, "forbidden", "not your session")
		return
	}
	if s.uploadFailure != 0 {
		writeError(w, s.uploadFailure, "unavailable", "uploads fail on purpose")
		return
	}
	if r.Method == "DELETE" {
		delete(s.turns[sessionID], seq)
		s.turnDeletes = append(s.turnDeletes, TurnUpload{SessionID: sessionID, TurnSeq: seq})
		s.emitLocked(api.Event{Type: api.EventTurnDeleted, At: time.Now().UTC(), SessionID: sessionID, TurnSeq: seq})
		w.WriteHeader(204)
		return
	}
	if s.maxTurnSize > 0 && r.ContentLength > s.maxTurnSize {
		writeError(w, 400, "bad_request", "invalid JSON body: http: request body too large")
		return
	}
	var req api.UploadTurnRequest
	if decode(r, &req) != nil || req.TurnSeq != seq {
		writeError(w, 400, "bad_request", "body must carry the path's turn_seq")
		return
	}
	if s.turns[sessionID] == nil {
		s.turns[sessionID] = map[int64]*api.UploadTurnRequest{}
	}
	t, ok := s.turns[sessionID][seq]
	if !ok {
		t = &api.UploadTurnRequest{TurnSeq: seq}
		s.turns[sessionID][seq] = t
	}
	// idempotent by entry key, as the real server: a key the turn holds
	// keeps its first content
	for _, e := range req.Entries {
		if !slices.ContainsFunc(t.Entries, func(o api.TranscriptEntry) bool { return o.Key == e.Key }) {
			t.Entries = append(t.Entries, e)
		}
	}
	// uploads add to a turn's repositories
	if req.Repos != nil {
		t.Repos = api.UnionRepos(t.Repos, req.Repos)
	}
	s.uploads = append(s.uploads, TurnUpload{SessionID: sessionID, TurnSeq: seq, Entries: len(req.Entries)})
	w.WriteHeader(204)
}

func (s *Server) registerLocked(wsID string, req api.RegisterSessionRequest) (api.RegisterSessionResponse, error) {
	ws := s.workstations[wsID]
	// like the server, a workstation registering the same harness session
	// again revives it under its id
	for id, sess := range s.sessions {
		if s.sessionWS[id] == wsID && sess.Harness == req.Harness && sess.HarnessSessionID == req.HarnessSessionID {
			sess.Repo, sess.Attributes, sess.State, sess.EndedAt = req.Repo, req.Attributes, api.StateIdle, nil
			return api.RegisterSessionResponse{Session: *sess, Rooms: s.joinAllLocked(sess.ID, req.AutoJoin)}, nil
		}
	}
	sess := &api.Session{
		ID:               s.id("sess"),
		Owner:            api.Principal{Person: ws.person},
		Harness:          req.Harness,
		HarnessSessionID: req.HarnessSessionID,
		Repo:             req.Repo,
		Attributes:       req.Attributes,
		State:            api.StateIdle,
		StartedAt:        time.Now(),
	}
	sess.Owner.SessionID = sess.ID
	s.sessions[sess.ID] = sess
	s.sessionWS[sess.ID] = wsID
	return api.RegisterSessionResponse{Session: *sess, Rooms: s.joinAllLocked(sess.ID, req.AutoJoin)}, nil
}

// joinAllLocked joins the proposed rooms with a key, and general.
func (s *Server) joinAllLocked(sessionID string, refs []api.RoomRef) []api.Room {
	var rooms []api.Room
	for _, ref := range refs {
		key := ref.Key
		if ref.Kind == api.RoomGeneral && key == "" {
			key = "general"
		}
		if key != "" {
			rooms = append(rooms, s.roomLocked(s.joinLocked(sessionID, ref.Kind, key)))
		}
	}
	return rooms
}

// audienceLocked is the room of a post about a scope: the ticket's, or the
// repository's, which for an alert or incident is the author's.
func (s *Server) audienceLocked(author string, sc api.Scope) string {
	switch {
	case sc.Kind == api.ScopeTicket:
		return s.ensureRoomLocked(api.RoomTask, sc.Key)
	case sc.Kind.InRepo():
		return s.ensureRoomLocked(api.RoomRepo, sc.Repo)
	}
	if sess, ok := s.sessions[author]; ok {
		return s.ensureRoomLocked(api.RoomRepo, sess.Repo)
	}
	return ""
}

func (s *Server) joinLocked(sessionID string, kind api.RoomKind, key string) string {
	id := s.ensureRoomLocked(kind, key)
	s.members[id][sessionID] = true
	return id
}

func (s *Server) ensureRoomLocked(kind api.RoomKind, key string) string {
	id, ok := s.roomKeys[string(kind)+"/"+key]
	if !ok {
		id = s.id("room")
		s.rooms[id] = &api.Room{ID: id, Kind: kind, Key: key}
		s.roomKeys[string(kind)+"/"+key] = id
		s.members[id] = map[string]bool{}
	}
	return id
}

func (s *Server) roomLocked(id string) api.Room {
	room := *s.rooms[id]
	room.Online = len(s.members[id])
	return room
}

func (s *Server) postLocked(author api.Principal, req api.PostMessageRequest) (api.Message, error) {
	roomID := req.RoomID
	if req.ToSessionID != "" {
		if _, ok := s.sessions[req.ToSessionID]; !ok {
			return api.Message{}, fmt.Errorf("no such session %s", req.ToSessionID)
		}
		pair := []string{author.SessionID, req.ToSessionID}
		sort.Strings(pair)
		roomID = s.joinLocked(req.ToSessionID, api.RoomDirect, strings.Join(pair, "|"))
		if author.SessionID != "" {
			s.members[roomID][author.SessionID] = true
		}
	} else if parent, ok := s.messages[req.ThreadID]; roomID == "" && ok {
		roomID = parent.RoomID
	} else if roomID == "" && req.Scope != nil {
		roomID = s.audienceLocked(author.SessionID, *req.Scope)
	}
	if _, ok := s.rooms[roomID]; !ok {
		return api.Message{}, fmt.Errorf("no such message %s", req.ThreadID)
	}
	// threads do not nest: a reply to a reply joins the root's thread, and
	// an answer there wakes the session that asked the root question
	asker := ""
	if parent, ok := s.messages[req.ThreadID]; ok {
		if parent.ThreadID != "" {
			req.ThreadID = parent.ThreadID
		}
		if root, ok := s.messages[req.ThreadID]; ok && root.Kind == api.KindQuestion {
			asker = root.Author.SessionID
		}
	}
	about := req.Scope
	if root, ok := s.messages[req.ThreadID]; ok && about == nil {
		about = root.About
	}
	s.seq++
	now := time.Now().UTC()
	m := api.Message{
		Scope: req.Scope, About: about, Direct: s.rooms[roomID].Kind == api.RoomDirect,
		ID: s.id("msg"), Seq: s.seq, RoomID: roomID, Author: author, Kind: req.Kind,
		Body: req.Body, ThreadID: req.ThreadID, Mentions: req.Mentions,
		Subject: req.Subject, NeedsDecision: req.NeedsDecision,
		CreatedAt: now, ExpiresAt: now.Add(90 * 24 * time.Hour),
	}
	s.messages[m.ID] = &m
	s.askedTo[m.ID] = req.ToSessionID
	var deliveries []api.Delivery
	for id, sess := range s.sessions {
		if id == author.SessionID || sess.State == api.StateEnded {
			continue
		}
		member := s.members[roomID][id]
		switch {
		case req.Kind == api.KindAnswer && asker == id:
			deliveries = append(deliveries, api.Delivery{SessionID: id, Urgency: api.UrgencyWake, Reason: api.ReasonAnswer})
		case req.ToSessionID == id && req.Kind == api.KindQuestion:
			deliveries = append(deliveries, api.Delivery{SessionID: id, Urgency: api.UrgencyWake, Reason: api.ReasonQuestion})
		case slices.Contains(req.Mentions, id):
			deliveries = append(deliveries, api.Delivery{SessionID: id, Urgency: api.UrgencyWake, Reason: api.ReasonMention})
		case req.ToSessionID == id:
			deliveries = append(deliveries, api.Delivery{SessionID: id, Urgency: api.UrgencyWake, Reason: api.ReasonDirect})
		case member && req.Kind == api.KindWarning:
			deliveries = append(deliveries, api.Delivery{SessionID: id, Urgency: api.UrgencyBoundary, Reason: api.ReasonWarning})
		}
	}
	sort.Slice(deliveries, func(i, j int) bool { return deliveries[i].SessionID < deliveries[j].SessionID })
	s.emitLocked(api.Event{Seq: m.Seq, Type: api.EventMessageCreated, At: now, Message: &m, Deliveries: deliveries, RoomID: roomID})
	return m, nil
}

func (s *Server) retractLocked(id string) {
	m, ok := s.messages[id]
	if !ok {
		return
	}
	delete(s.messages, id)
	s.seq++
	s.emitLocked(api.Event{Seq: s.seq, Type: api.EventMessageRetracted, At: time.Now().UTC(), MessageID: id, RoomID: m.RoomID})
}

func (s *Server) emitLocked(ev api.Event) {
	if ev.Seq == 0 {
		s.seq++
		ev.Seq = s.seq
	}
	s.events = append(s.events, ev)
	close(s.notify)
	s.notify = make(chan struct{})
	if ev.Type != api.EventInboxChanged {
		s.inboxChangedLocked()
	}
}

// forWorkstation keeps the deliveries of one workstation's sessions.
func (s *Server) forWorkstationLocked(ev api.Event, ws string) api.Event {
	if len(ev.Deliveries) == 0 {
		return ev
	}
	var keep []api.Delivery
	for _, d := range ev.Deliveries {
		if s.sessionWS[d.SessionID] == ws {
			keep = append(keep, d)
		}
	}
	ev.Deliveries = keep
	return ev
}

func (s *Server) serveEvents(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	c, ok := s.authLocked(r)
	if !ok || c.ws == "" {
		s.mu.Unlock()
		writeError(w, 401, "unauthenticated", "workstation credential required")
		return
	}
	s.connects++
	header := r.Header.Get("Last-Event-ID")
	s.lastEventIDs = append(s.lastEventIDs, header)
	cursor, _ := strconv.ParseInt(header, 10, 64)
	if cursor > 0 && cursor < s.replayFloor {
		s.mu.Unlock()
		writeError(w, 410, "cursor_expired", "cursor older than the replay window")
		return
	}
	sub := &subscriber{ws: c.ws, cancel: make(chan struct{})}
	s.subs[sub] = struct{}{}
	// unacknowledged wake deliveries the cursor already passed are re-sent
	var resend []api.Event
	for _, ev := range s.events {
		if ev.Seq > cursor || ev.Type != api.EventMessageCreated {
			continue
		}
		if _, live := s.messages[ev.Message.ID]; !live {
			continue
		}
		ev = s.forWorkstationLocked(ev, c.ws)
		var pending []api.Delivery
		for _, d := range ev.Deliveries {
			if d.Urgency == api.UrgencyWake && !s.acked[ev.Message.ID+"|"+d.SessionID] {
				pending = append(pending, d)
			}
		}
		if len(pending) > 0 {
			ev.Deliveries = pending
			resend = append(resend, ev)
		}
	}
	s.mu.Unlock()

	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(200)
	write := func(ev api.Event, withID bool) bool {
		data, _ := json.Marshal(ev)
		if withID {
			if _, err := fmt.Fprintf(w, "id: %d\n", ev.Seq); err != nil {
				return false
			}
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, data); err != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}
	_, _ = fmt.Fprint(w, ": hello\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	// like the real server, re-sent deliveries carry no id, so the client's
	// cursor does not move back
	for _, ev := range resend {
		if !write(ev, false) {
			return
		}
	}
	for {
		s.mu.Lock()
		var batch []api.Event
		for _, ev := range s.events {
			if ev.Seq <= cursor {
				continue
			}
			if person, ok := s.inboxPerson[ev.Seq]; ok && person != c.person {
				cursor = ev.Seq // another person's inbox
				continue
			}
			batch = append(batch, s.forWorkstationLocked(ev, c.ws))
		}
		notify := s.notify
		s.mu.Unlock()
		for _, ev := range batch {
			if !write(ev, true) {
				return
			}
			cursor = ev.Seq
		}
		select {
		case <-notify:
		case <-sub.cancel:
			return
		case <-r.Context().Done():
			s.mu.Lock()
			delete(s.subs, sub)
			s.mu.Unlock()
			return
		}
	}
}

// threadLocked answers a page of the thread of a message, newest first;
// with mark_read the session's deliveries of them count as acknowledged.
func (s *Server) threadLocked(w http.ResponseWriter, r *http.Request, c caller, id string) {
	msg, ok := s.messages[id]
	if !ok {
		writeError(w, 404, "not_found", "no such message")
		return
	}
	root := msg.ThreadID
	if root == "" {
		root = msg.ID
	}
	q := r.URL.Query()
	reader := q.Get("mark_read")
	if reader != "" && s.sessionWS[reader] != c.ws {
		writeError(w, 403, "forbidden", "not your session")
		return
	}
	page := s.pageLocked(q, func(m *api.Message) bool { return m.ID == root || m.ThreadID == root })
	if reader != "" && len(page.Messages) > 0 {
		var ids []string
		for _, m := range page.Messages {
			s.acked[m.ID+"|"+reader] = true
			ids = append(ids, m.ID)
		}
		sort.Strings(ids)
		s.emitLocked(api.Event{Type: api.EventMessagesRead, At: time.Now().UTC(), SessionID: reader, RoomID: msg.RoomID, MessageIDs: ids})
	}
	writeJSON(w, 200, page)
}

// pageLocked is the page of the messages keep selects that the before, after
// and limit parameters ask for, newest first.
func (s *Server) pageLocked(q url.Values, keep func(*api.Message) bool) api.MessagePage {
	before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	after, _ := strconv.ParseInt(q.Get("after"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	out := []api.Message{}
	for _, m := range s.messages {
		if keep(m) && (before == 0 || m.Seq < before) && m.Seq > after {
			out = append(out, *m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq > out[j].Seq })
	if len(out) > limit {
		return api.MessagePage{Messages: out[:limit], Truncated: true, NextBefore: out[limit-1].Seq}
	}
	return api.MessagePage{Messages: out}
}

// presenceLocked lists the running sessions of a repository, or those whose
// ticket attribute is the ticket; the fake keeps no responsibilities.
func (s *Server) presenceLocked(w http.ResponseWriter, r *http.Request) {
	repo, ticket := r.URL.Query().Get("repo"), r.URL.Query().Get("ticket")
	if (repo == "") == (ticket == "") {
		writeError(w, 400, "bad_request", "set exactly one of repo and ticket")
		return
	}
	if strings.HasPrefix(repo+ticket, "forbidden") {
		writeError(w, 403, "forbidden", "no read access")
		return
	}
	out := []api.Presence{}
	for _, sess := range s.sessions {
		if sess.State == api.StateEnded || sess.Private ||
			!(repo != "" && sess.Repo == repo || ticket != "" && api.AttributeValue(sess.Attributes, "ticket") == ticket) {
			continue
		}
		out = append(out, api.Presence{Session: *sess, LastSeen: time.Now()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Session.ID < out[j].Session.ID })
	writeJSON(w, 200, out)
}
