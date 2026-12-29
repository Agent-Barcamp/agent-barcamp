// Package server is the Agent Barcamp server: the HTTP API, the event
// stream and the maintenance jobs.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/blob"
	"github.com/Agent-Barcamp/agent-barcamp/internal/fanout"
	"github.com/Agent-Barcamp/agent-barcamp/internal/providers"
	"github.com/Agent-Barcamp/agent-barcamp/internal/scan"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
	"github.com/Agent-Barcamp/agent-barcamp/internal/summary"
)

// Timing of presence and the event stream.
const (
	// offlineAfter is how long a silent session still counts as online.
	offlineAfter = 3 * time.Minute
	// silentSession is how long a session that never ended (its process was
	// killed, its workstation crashed or slept) must be silent before it is
	// summarized and before the questions it was asked leave its owner's
	// inbox. They come back once the session is heard from again.
	silentSession = time.Hour
	// eventReplay is how long events can be replayed with Last-Event-ID.
	eventReplay = 24 * time.Hour
	// keepAlive is the interval of comment lines on the event stream.
	keepAlive = 15 * time.Second
	// maxBody limits request bodies.
	maxBody = 1 << 20
	// maxHistoryBytes caps the messages of one page of a room's history.
	maxHistoryBytes = 32 << 10
	// postRate is how many messages a session posts per minute at most.
	postRate = 20
)

// Deps are the server's collaborators.
type Deps struct {
	Store  *store.Store
	Fanout fanout.Fanout
	Access providers.AccessProvider
	Tasks  providers.TaskProvider
	// SessionConfig is published to helpers at GET /api/v1/session-config.
	SessionConfig api.SessionConfig
	// Enrolment verifies OIDC access tokens at enrolment; nil refuses them.
	Enrolment auth.TokenVerifier
	// ServiceAccounts checks in-cluster agents' tokens.
	ServiceAccounts auth.ServiceAccountReviewer
	// Subjects tell when the subject of a scope of a kind ended; a kind
	// without one takes no term "until the subject ends". New adds those the
	// access and task providers offer.
	Subjects map[api.ScopeKind]providers.SubjectProvider
	// Objects keeps large turn bodies; nil keeps every body in PostgreSQL.
	Objects blob.Store
	// Scanner re-scans uploaded turns; nil turns the re-scan off.
	Scanner scan.Scanner
	// Summarizer writes session summaries; nil turns them off.
	Summarizer summary.Summarizer
	// Sealer seals refresh tokens at rest; nil means none are stored.
	Sealer *auth.Sealer
	// WorkstationTokens refreshes the groups of workstations with the
	// helpers' client; WebTokens those of web sessions with the web UI's
	// client. Either may be nil.
	WorkstationTokens auth.Refresher
	WebTokens         auth.Refresher
	Metrics           *Metrics
	Log               *slog.Logger
}

// Server serves the API.
type Server struct {
	Deps
	cfg Config
	// keepAlive is a field so tests can shorten it.
	keepAlive time.Duration
	// searchPage and searchScan bound how many candidates one search reads
	// per query and in total; fields so tests can shorten them.
	searchPage, searchScan int
	// scopePage is how many messages a page of a scope's history holds.
	scopePage int
	// postRate is the session post limit per minute; a field so tests can
	// change it.
	postRate int
	// scanWake asks the scan loop to look for new turns.
	scanWake chan struct{}
	// retractWake asks the retraction loop to look for due jobs.
	retractWake chan struct{}
	// standing holds, by session, what its standing responsibilities are
	// next recorded from while a recording runs, and standingJobs counts
	// the recordings (WaitStanding).
	standingMu   sync.Mutex
	standing     map[string]*standingRequest
	standingJobs sync.WaitGroup
}

// New returns a server.
func New(cfg Config, d Deps) *Server {
	if d.ServiceAccounts == nil {
		d.ServiceAccounts = auth.NoServiceAccounts{}
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	if d.Metrics == nil {
		d.Metrics = NewMetrics()
	}
	if d.Subjects == nil {
		d.Subjects = subjects(d.Access, d.Tasks)
	}
	return &Server{Deps: d, cfg: cfg, keepAlive: keepAlive, searchPage: searchPage, searchScan: searchScan, scopePage: scopePage,
		postRate: postRate, scanWake: make(chan struct{}, 1),
		retractWake: make(chan struct{}, 1), standing: map[string]*standingRequest{}}
}

// Handler returns the API's HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	handle := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, s.Metrics.instrument(h)) }
	authed := func(pattern string, h func(http.ResponseWriter, *http.Request, auth.Identity)) {
		handle(pattern, s.authenticated(h))
	}

	handle("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	handle("GET /readyz", s.handleReady)

	s.registerListRoutes(authed)
	s.registerAttentionRoutes(authed)
	s.registerResponsibilityRoutes(authed)

	handle("GET /api/v1/config", s.handleConfig)
	handle("POST /api/v1/workstations", s.handleEnrol)
	authed("GET /api/v1/workstations", s.handleListWorkstations)
	authed("DELETE /api/v1/workstations/{id}", s.handleRevokeWorkstation)

	authed("GET /api/v1/session-config", s.handleSessionConfig)
	authed("GET /api/v1/me/preferences", s.handleGetPreferences)
	authed("PUT /api/v1/me/preferences", s.handlePutPreferences)
	authed("POST /api/v1/sessions", s.handleRegisterSession)
	authed("PATCH /api/v1/sessions/{id}", s.handleUpdateSession)
	authed("POST /api/v1/sessions/{id}/end", s.handleEndSession)
	authed("GET /api/v1/sessions/{id}", s.handleGetSession)

	authed("GET /api/v1/rooms", s.handleListRooms)
	authed("POST /api/v1/rooms/join", s.handleJoin)
	authed("POST /api/v1/rooms/{id}/leave", s.handleLeave)
	authed("GET /api/v1/rooms/{id}/messages", s.handleListMessages)
	authed("GET /api/v1/rooms/{id}/presence", s.handlePresence)
	authed("GET /api/v1/rooms/{id}/participants", s.handleParticipants)

	authed("POST /api/v1/messages", s.handlePostMessage)
	authed("GET /api/v1/messages/{id}", s.handleGetMessage)
	authed("GET /api/v1/messages/{id}/thread", s.handleThread)
	authed("GET /api/v1/presence", s.handleScopePresence)
	authed("DELETE /api/v1/messages/{id}", s.handleDeleteMessage)

	authed("GET /api/v1/events", s.handleEvents)
	authed("POST /api/v1/deliveries", s.handleAck)

	s.memoryRoutes(authed)
	// Unknown paths and methods under /api/ answer with an api.Error.
	handle("/api/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "no such endpoint")
	})
	return mux
}

// handleConfig tells helpers how to sign in for enrolment.
func (s *Server) handleConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, api.ServerConfig{
		OIDCIssuer:   s.cfg.OIDCIssuer,
		OIDCClientID: s.cfg.OIDCClientID,
		OIDCScopes:   append([]string{}, strings.Fields(s.cfg.OIDCScopes)...),
	})
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.Store.Ping(ctx); err != nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "database unreachable")
		return
	}
	w.WriteHeader(http.StatusOK)
}

// authenticated resolves the caller from the bearer token.
func (s *Server) authenticated(h func(http.ResponseWriter, *http.Request, auth.Identity)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := s.identify(r)
		if err != nil {
			if !errors.Is(err, auth.ErrUnauthenticated) {
				s.Log.Error("authentication failed", "err", err)
				writeError(w, http.StatusInternalServerError, "internal", "authentication failed")
				return
			}
			code := "unauthorized"
			if errors.Is(err, auth.ErrServiceUnknown) {
				code = "service_unknown"
			}
			writeError(w, http.StatusUnauthorized, code, err.Error())
			return
		}
		h(w, r, id)
	}
}

func (s *Server) identify(r *http.Request) (auth.Identity, error) {
	// The web UI calls the API in process for the signed-in person.
	if id, ok := auth.IdentityFrom(r.Context()); ok {
		return id, nil
	}
	token, ok := auth.BearerToken(r.Header.Get("Authorization"))
	if !ok {
		return auth.Identity{}, auth.ErrUnauthenticated
	}
	if c, ok := auth.ParseDevToken(token); ok {
		if !s.cfg.DevAuth {
			return auth.Identity{}, auth.ErrUnauthenticated
		}
		ws, err := s.Store.EnsureDevWorkstation(r.Context(), c.Person, c.Groups)
		if err != nil {
			return auth.Identity{}, err
		}
		return s.identityOf(ws), nil
	}
	if auth.LooksLikeJWT(token) {
		id, err := s.ServiceAccounts.Review(r.Context(), token)
		if err != nil {
			return id, err
		}
		ws, err := s.Store.EnsureServiceWorkstation(r.Context(), id.Service.Name, id.Person)
		if err != nil {
			return auth.Identity{}, err
		}
		id.WorkstationID = ws.ID
		return id, nil
	}
	ws, err := s.Store.WorkstationByCredential(r.Context(), auth.HashCredential(token))
	if errors.Is(err, store.ErrNotFound) {
		return auth.Identity{}, auth.ErrUnauthenticated
	}
	if err != nil {
		return auth.Identity{}, err
	}
	return s.identityOf(ws), nil
}

// identityOf is the identity of a workstation, with its groups only while
// they are fresh, and for an in-cluster agent's with its service as it is
// configured now.
func (s *Server) identityOf(ws store.Workstation) auth.Identity {
	id := auth.Identity{
		Person: ws.Person, DisplayName: ws.DisplayName, WorkstationID: ws.ID,
		Groups: s.cfg.Freshness().Groups(ws.Groups, ws.GroupsRefreshedAt, time.Now()),
	}
	if name, ok := strings.CutPrefix(ws.Name, store.ServiceWorkstationPrefix); ok && strings.HasPrefix(ws.Person, auth.TeamPrefix) {
		// a service no longer configured is the empty one, which reads nothing
		svc, _ := s.ServiceAccounts.Service(name)
		id.Service = &svc
	}
	return id
}

func (s *Server) isAdmin(id auth.Identity) bool    { return id.Subject().InGroup(s.cfg.AdminsGroup) }
func (s *Server) isOperator(id auth.Identity) bool { return id.Subject().InGroup(s.cfg.OperatorsGroup) }

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// validID reports whether s is a UUID, as every server-issued id is.
func validID(s string) bool { return uuidPattern.MatchString(s) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, api.Error{Code: code, Message: msg})
}

// fail answers an unexpected error.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	if r.Context().Err() != nil {
		return
	}
	s.Log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	writeError(w, http.StatusInternalServerError, "internal", "internal error")
}

// decode reads a JSON body into v. Unknown fields are ignored, because
// clients may be newer than the server.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeLimit(w, r, v, maxBody)
}

// decodeLimit is decode with a body limit of limit bytes.
func decodeLimit(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body: "+err.Error())
		return false
	}
	if _, err := dec.Token(); err != io.EOF {
		writeError(w, http.StatusBadRequest, "bad_request", "trailing data after JSON body")
		return false
	}
	return true
}
