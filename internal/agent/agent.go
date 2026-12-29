package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/capture"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client"
	"github.com/Agent-Barcamp/agent-barcamp/internal/redact"
)

// Deliverer pushes framed peer messages into the sessions of one harness.
type Deliverer interface {
	// Push hands text to the session now. An error means nothing was
	// handed over, so the helper may try again.
	Push(ctx context.Context, s *Session, messageID, text string) error
	// Busy reports whether the session runs a turn, when the harness
	// records it; known is false otherwise.
	Busy(s *Session) (busy, known bool)
	// Transcript returns the file in which the harness records what the
	// session received; "" when unknown.
	Transcript(s *Session) string
	// HookRoute reports whether a busy session takes messages at its turn
	// boundary hooks instead of through Push.
	HookRoute() bool
}

// Config configures the helper. Zero values take the defaults.
type Config struct {
	Paths Paths
	// Server picks the credential when several are stored.
	Server string
	// IdleTimeout stops the helper this long after its last session ended;
	// default 10 minutes.
	IdleTimeout time.Duration
	// HeartbeatInterval is how often session state goes to the server;
	// default 45 s, at most 60 s.
	HeartbeatInterval time.Duration
	// Tick is how often queued deliveries and confirmations are checked;
	// default 500 ms.
	Tick time.Duration
	// ConfirmWindow is how long the helper watches a transcript for a
	// delivered message before it counts as in doubt; default 15 minutes.
	ConfirmWindow time.Duration
	// MinBackoff and MaxBackoff bound delivery retries; default 1 s and 60 s.
	MinBackoff, MaxBackoff time.Duration
	// StreamMinBackoff, StreamMaxBackoff and KeepAlive tune the event stream.
	StreamMinBackoff, StreamMaxBackoff, KeepAlive time.Duration
	// Deliverers overrides the deliverer per harness.
	Deliverers map[api.Harness]Deliverer
	// HoldWindow is how long a captured turn waits before it uploads;
	// default 2 minutes.
	HoldWindow time.Duration
	// CheckpointInterval is how often a running turn is captured; default
	// 5 minutes.
	CheckpointInterval time.Duration
	// StopSettle is how long a capture waits after a Stop hook, because
	// the harness writes its transcript a little after the hook; default
	// 1 s.
	StopSettle time.Duration
	// UploadMaxBackoff bounds the wait between failed uploads; default 5
	// minutes.
	UploadMaxBackoff time.Duration
	// UploadBatchSize bounds the entries of one upload request in bytes; a
	// larger turn is sent in several requests. Default 4 MiB, half of the
	// server's default --max-turn-size.
	UploadBatchSize int
	// CleanupPeriod is how long the harness keeps local transcripts; the
	// status warns when queued turns approach it. Default Claude Code's
	// cleanupPeriodDays, else 30 days.
	CleanupPeriod time.Duration
	// MaxToolOutput bounds the text kept of one tool call's input or
	// output; default 16 KiB.
	MaxToolOutput int
	// RedactRules is a Gitleaks-format rule file applied in addition to
	// the default rules; default redact.toml in the config directory, when
	// it exists.
	RedactRules string
	// OpenBrowser opens the sign-in page of POST /v1/enrol; nil uses the
	// OS's opener.
	OpenBrowser func(string) error
	// Log receives the helper's log; nil discards it.
	Log io.Writer
	// Version is the release the helper reports; default Version.
	Version string
}

// Session is one harness session the helper serves.
type Session struct {
	// exchanges and inbox are the server's counts for the session, as
	// read at readAt; status asks again once checkedAt is old or zero.
	exchanges        api.Exchanges
	inbox            inboxSize
	readAt           time.Time
	checkedAt        time.Time
	Harness          api.Harness `json:"harness"`
	HarnessSessionID string      `json:"harness_session_id"`
	SessionHandle    string      `json:"session_handle,omitempty"`
	ServerID         string      `json:"server_id,omitempty"`
	TranscriptPath   string      `json:"transcript_path,omitempty"`
	Cwd              string      `json:"cwd,omitempty"`
	PID              int         `json:"pid,omitempty"`
	InboxSocket      string      `json:"inbox_socket,omitempty"`
	InboxToken       string      `json:"inbox_token,omitempty"`
	// Repo is the repository last sent to the server.
	Repo string `json:"repo,omitempty"`
	// WorkDir is the working directory the transcript recorded last; the
	// session works in its repository now. Empty until a capture saw one.
	WorkDir string `json:"work_dir,omitempty"`
	// Attributes are the attributes last sent to the server.
	Attributes []api.Attribute  `json:"attributes,omitempty"`
	State      api.SessionState `json:"state"`
	Private    bool             `json:"private"`
	// Rooms are those the server says the session is in, which the status
	// lists for clients before 0.18.0.
	Rooms     []api.Room `json:"rooms,omitempty"`
	StartedAt time.Time  `json:"started_at"`
	// LastHook is when a hook of the session last reached the helper.
	LastHook time.Time `json:"last_hook"`
	// WorkingOn is what the session's agent says it works on, and
	// WorkingOnBranch the branch it was set on; never kept while private.
	WorkingOn       string `json:"working_on,omitempty"`
	WorkingOnBranch string `json:"working_on_branch,omitempty"`
	// ToolClaims are the claims barcamp_working_on made (api.HelperClaims).
	ToolClaims map[string]time.Time `json:"tool_claims,omitempty"`
	// Nudged is the condition the prompt hook last reminded the agent of
	// (workingOnNudge).
	Nudged string `json:"nudged,omitempty"`
	// ToldName is the person's too long name for the session that the
	// prompt hook last told them about (longNameNotice).
	ToldName string `json:"told_name,omitempty"`
}

// inboxSize counts an inbox, the person's or one session's.
type inboxSize struct {
	forYou    int // what waits there
	heldTurns int // the held turns among forYou
}

// item is one framed text waiting for delivery into one session.
type item struct {
	Key        string      `json:"key"`
	MessageID  string      `json:"message_id"`
	HSID       string      `json:"harness_session_id"`
	ServerID   string      `json:"session_id"`
	Urgency    api.Urgency `json:"urgency"`
	Text       string      `json:"text"`
	Marker     string      `json:"marker"`
	Retraction bool        `json:"retraction,omitempty"`
	Source     Source      `json:"source"`
	// Reason is why the server delivered the message.
	Reason   api.DeliveryReason `json:"reason,omitempty"`
	Attempts int                `json:"attempts"`
	NextAt   time.Time          `json:"next_at"`
}

// Journal states. An entry exists from the moment a text is handed to a
// session, so it is never handed over twice.
const (
	journalSent      = "sent"      // handed over, waiting for the transcript
	journalConfirmed = "confirmed" // seen in the transcript, not yet acknowledged
	journalAcked     = "acked"     // acknowledged to the server
	journalInDoubt   = "in_doubt"  // never seen; not sent again
)

type journalEntry struct {
	MessageID  string    `json:"message_id"`
	HSID       string    `json:"harness_session_id"`
	ServerID   string    `json:"session_id"`
	State      string    `json:"state"`
	Retraction bool      `json:"retraction,omitempty"`
	Marker     string    `json:"marker"`
	Transcript string    `json:"transcript,omitempty"`
	Offset     int64     `json:"offset"`
	Source     Source    `json:"source"`
	SentAt     time.Time `json:"sent_at"`
}

// state is what survives a restart of the helper.
type state struct {
	Cursor   int64                    `json:"cursor"`
	Sessions map[string]*Session      `json:"sessions"`
	Queue    []*item                  `json:"queue"`
	Journal  map[string]*journalEntry `json:"journal"`
	// Arrivals records, by delivery key, how and when messages reached
	// sessions.
	Arrivals map[string]*api.SessionDelivery `json:"arrivals,omitempty"`
}

// Agent is the workstation helper.
type Agent struct {
	cfg        Config
	log        *log.Logger
	deliverers map[api.Harness]Deliverer

	mu         sync.Mutex
	ctx        context.Context    // Run's, for work that outlives a request
	stop       context.CancelFunc // ends Run, for a handover to a newer release
	cred       *Credential
	srv        *client.Client
	enrol      enrolment
	dropStream context.CancelFunc // ends the event stream of the current credential
	credWake   chan struct{}      // a new credential is stored
	beatNow    chan struct{}
	connected  bool
	inbox      inboxSize   // the person's inbox, for a status without a session
	prefs      Preferences // the person's switches on the server, as read last
	st         state
	rooms      map[string]api.Room // room id -> room
	// online counts the sessions online at the sessions' repositories and
	// tickets, as the server last said.
	online     map[api.StatusPlace]int
	authors    map[string]api.Session // server session id -> session
	lastActive time.Time
	// ended is when sessions ended, by harness session id.
	ended    map[string]time.Time
	wake     chan struct{}
	memWake  chan struct{}
	inflight map[string]bool
	mem      memory
	// org is the server's session configuration, fetched at most every
	// orgRefresh; configErr the last configuration problem logged.
	org       api.SessionConfig
	orgAt     time.Time
	configErr string
	// slow keeps the values of command sources per session.
	slow map[string]*slowCache
	// repos finds the repositories of the paths transcripts name.
	repos repoResolver
	// touches remembers what sessions reported before tool calls.
	touches touchState
}

// New returns a helper for cfg.
func New(cfg Config) (*Agent, error) {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&cfg.IdleTimeout, 10*time.Minute)
	def(&cfg.HeartbeatInterval, 45*time.Second)
	if cfg.HeartbeatInterval > 60*time.Second {
		cfg.HeartbeatInterval = 60 * time.Second
	}
	def(&cfg.Tick, 500*time.Millisecond)
	def(&cfg.ConfirmWindow, 15*time.Minute)
	def(&cfg.MinBackoff, time.Second)
	def(&cfg.MaxBackoff, 60*time.Second)
	def(&cfg.HoldWindow, 2*time.Minute)
	def(&cfg.CheckpointInterval, 5*time.Minute)
	def(&cfg.StopSettle, time.Second)
	def(&cfg.UploadMaxBackoff, 5*time.Minute)
	if cfg.UploadBatchSize <= 0 {
		cfg.UploadBatchSize = 4 << 20
	}
	if cfg.CleanupPeriod <= 0 {
		cfg.CleanupPeriod = claudeCleanupPeriod(ClaudeHome())
	}
	if cfg.MaxToolOutput <= 0 {
		cfg.MaxToolOutput = capture.DefaultMaxToolOutput
	}
	if cfg.RedactRules == "" {
		if p := filepath.Join(cfg.Paths.Config, "redact.toml"); fileExists(p) {
			cfg.RedactRules = p
		}
	}
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	if cfg.Version == "" {
		cfg.Version = Version
	}
	deliverers := map[api.Harness]Deliverer{
		api.HarnessClaudeCode: &ClaudeDeliverer{},
		api.HarnessCodex:      &CodexDeliverer{},
	}
	for h, d := range cfg.Deliverers {
		deliverers[h] = d
	}
	a := &Agent{
		cfg:        cfg,
		log:        log.New(cfg.Log, "agent-barcamp: ", log.LstdFlags),
		deliverers: deliverers,
		slow:       map[string]*slowCache{},
		ended:      map[string]time.Time{},
		st: state{Sessions: map[string]*Session{}, Journal: map[string]*journalEntry{},
			Arrivals: map[string]*api.SessionDelivery{}},
		rooms:    map[string]api.Room{},
		authors:  map[string]api.Session{},
		ctx:      context.Background(),
		wake:     make(chan struct{}, 1),
		memWake:  make(chan struct{}, 1),
		credWake: make(chan struct{}, 1),
		beatNow:  make(chan struct{}, 1),
		inflight: map[string]bool{},
		mem:      memory{sessions: map[string]*memSession{}},
	}
	// without its redactor the helper captures nothing, rather than
	// uploading what local rules should have removed
	a.mem.redactor, a.mem.redactErr = redact.New(redact.Options{ExtraRules: cfg.RedactRules})
	if a.mem.redactErr != nil {
		a.log.Printf("session memory is off: %v", a.mem.redactErr)
	}
	return a, nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func (a *Agent) kick() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *Agent) kickMem() {
	select {
	case a.memWake <- struct{}{}:
	default:
	}
}

func (a *Agent) statePath() string { return filepath.Join(a.cfg.Paths.State, "state.json") }

func (a *Agent) loadState() {
	data, err := os.ReadFile(a.statePath())
	if err != nil {
		return
	}
	var st state
	if err := json.Unmarshal(data, &st); err != nil {
		a.log.Printf("ignoring unreadable state: %v", err)
		return
	}
	if st.Sessions == nil {
		st.Sessions = map[string]*Session{}
	}
	if st.Journal == nil {
		st.Journal = map[string]*journalEntry{}
	}
	if st.Arrivals == nil {
		st.Arrivals = map[string]*api.SessionDelivery{}
	}
	for _, it := range st.Queue {
		// an earlier helper queued the whole message; it goes out as a notice
		it.Text = noticeOfLegacyFrame(it.Text, it.MessageID)
	}
	a.st = st
	for _, s := range st.Sessions {
		for _, r := range s.Rooms {
			a.rooms[r.ID] = r
		}
	}
}

// persistLocked writes the state; the caller holds a.mu.
func (a *Agent) persistLocked() {
	data, err := json.Marshal(a.st)
	if err == nil {
		err = writePrivate(a.statePath(), data)
	}
	if err != nil {
		a.log.Printf("saving state: %v", err)
	}
}

// serverClient returns the server client, loading the credential when it
// is not loaded yet; nil when the workstation is not enrolled.
func (a *Agent) serverClient() *client.Client {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.srv != nil {
		return a.srv
	}
	server := a.cfg.Server
	if server == "" {
		server = DefaultServer(a.cfg.Paths.Config, os.Getenv)
	}
	cred, err := LoadCredential(a.cfg.Paths.Config, server)
	if err != nil {
		return nil
	}
	a.cred = &cred
	a.srv = client.New(cred.Server, cred.Credential)
	return a.srv
}

// Run serves until ctx ends or the helper has been idle for IdleTimeout.
func (a *Agent) Run(ctx context.Context) error {
	lock, err := acquireLock(filepath.Join(a.cfg.Paths.State, "agent.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := os.MkdirAll(filepath.Dir(a.cfg.Paths.Socket), 0o700); err != nil {
		return err
	}
	// the lock proves no other helper serves this socket
	_ = os.Remove(a.cfg.Paths.Socket)
	listener, err := net.Listen("unix", a.cfg.Paths.Socket)
	if err != nil {
		return err
	}
	defer os.Remove(a.cfg.Paths.Socket)
	if err := os.Chmod(a.cfg.Paths.Socket, 0o600); err != nil {
		listener.Close()
		return err
	}
	a.mu.Lock()
	a.loadState()
	a.loadMemoryLocked()
	a.lastActive = time.Now()
	a.mu.Unlock()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.mu.Lock()
	a.ctx, a.stop = ctx, cancel
	a.mu.Unlock()
	httpServer := &http.Server{Handler: a.Handler(), ReadHeaderTimeout: 10 * time.Second}
	var wg sync.WaitGroup
	run := func(f func(context.Context)) {
		wg.Add(1)
		go func() { defer wg.Done(); f(ctx) }()
	}
	run(a.streamLoop)
	run(a.deliveryLoop)
	run(a.heartbeatLoop)
	run(a.captureLoop)
	run(a.uploadLoop)
	run(func(ctx context.Context) { a.idleWatch(ctx, cancel) })
	serveErr := make(chan error, 1)
	go func() { serveErr <- httpServer.Serve(listener) }()
	a.log.Printf("serving on %s", a.cfg.Paths.Socket)
	select {
	case <-ctx.Done():
	case err = <-serveErr:
		cancel()
	}
	shutdown, done := context.WithTimeout(context.Background(), 3*time.Second)
	defer done()
	_ = httpServer.Shutdown(shutdown)
	wg.Wait()
	a.mu.Lock()
	a.persistLocked()
	a.mu.Unlock()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

func (a *Agent) idleWatch(ctx context.Context, stop context.CancelFunc) {
	interval := min(a.cfg.IdleTimeout/4, 30*time.Second)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		a.mu.Lock()
		idle := len(a.st.Sessions) == 0 && time.Since(a.lastActive) >= a.cfg.IdleTimeout && !a.memoryBusyLocked() && !a.enrol.running
		a.mu.Unlock()
		if idle {
			a.log.Printf("no session for %s, stopping", a.cfg.IdleTimeout)
			stop()
			return
		}
	}
}

// --- sessions ----------------------------------------------------------------

func registerResponseLocked(s *Session) api.RegisterSessionResponse {
	return api.RegisterSessionResponse{
		Session: api.Session{
			ID: s.ServerID, SessionHandle: s.SessionHandle, SessionName: api.SessionName(s.Attributes, s.ServerID), Harness: s.Harness, HarnessSessionID: s.HarnessSessionID,
			Repo: s.Repo, Attributes: append([]api.Attribute{}, s.Attributes...), State: s.State, Private: s.Private, StartedAt: s.StartedAt,
		},
		Rooms: append([]api.Room(nil), s.Rooms...),
	}
}

// errNotRegistered means the server has not taken the session yet; the
// heartbeat keeps trying.
var errNotRegistered = errors.New("the server has not registered the session yet")

// RegisterSession records a session and registers it with the server;
// fromHook says that a hook of the session asks.
func (a *Agent) RegisterSession(ctx context.Context, req api.HelperRegisterRequest, fromHook bool) (api.RegisterSessionResponse, error) {
	if req.HarnessSessionID == "" || req.Harness == "" {
		return api.RegisterSessionResponse{}, errors.New("harness and harness_session_id are required")
	}
	a.mu.Lock()
	opt := a.optOutLocked()
	if opt.Off {
		a.mu.Unlock()
		return api.RegisterSessionResponse{}, errBarcampOff
	}
	if a.staleLocked(req, fromHook) {
		a.mu.Unlock()
		return api.RegisterSessionResponse{}, errStaleSession
	}
	delete(a.ended, req.HarnessSessionID)
	s, ok := a.st.Sessions[req.HarnessSessionID]
	if !ok {
		// with memory switched off every session starts private
		s = &Session{Harness: req.Harness, HarnessSessionID: req.HarnessSessionID, State: api.StateIdle, StartedAt: time.Now().UTC(), Private: opt.MemoryOff}
		a.st.Sessions[req.HarnessSessionID] = s
	}
	// a resumed or cleared session keeps its registration with fresh paths
	if req.TranscriptPath != "" {
		s.TranscriptPath = req.TranscriptPath
	}
	if req.Cwd != "" {
		s.Cwd = req.Cwd
	}
	a.lastActive = time.Now()
	s.LastHook = time.Now()
	// a pid of an earlier process is not the one the session runs in now
	if s.PID > 0 && !PIDAlive(s.PID) {
		s.PID = 0
	}
	if req.PID > 0 {
		s.PID = req.PID
		a.endPreviousLocked(s)
	} else {
		// without a pid: the mod after a sign-in, or a hook the registry
		// does not name yet
		a.learnPIDLocked(s)
	}
	if req.InboxSocket != "" {
		s.InboxSocket, s.InboxToken = req.InboxSocket, req.InboxToken
	}
	a.persistLocked()
	a.syncMemLocked(s)
	if s.ServerID != "" {
		resp := registerResponseLocked(s)
		a.mu.Unlock()
		return resp, nil
	}
	cwd := s.Cwd
	a.mu.Unlock()
	return a.registerWithServer(ctx, req.HarnessSessionID, cwd)
}

func (a *Agent) registerWithServer(ctx context.Context, hsid, cwd string) (api.RegisterSessionResponse, error) {
	c := a.serverClient()
	repo, attrs, standing := a.describe(ctx, c, hsid, cwd)
	a.mu.Lock()
	s, ok := a.st.Sessions[hsid]
	if !ok {
		a.mu.Unlock()
		return api.RegisterSessionResponse{}, errors.New("the session ended")
	}
	s.Repo, s.Attributes = repo, attrs
	req := api.RegisterSessionRequest{Harness: s.Harness, HarnessSessionID: hsid, Repo: repo, Attributes: attrs, Scopes: &standing}
	private := s.Private
	a.mu.Unlock()
	if c == nil {
		a.mu.Lock()
		if s, ok := a.st.Sessions[hsid]; ok && a.enrol.running {
			// registered by the heartbeat once the sign-in is done
			defer a.mu.Unlock()
			return registerResponseLocked(s), errNotRegistered
		}
		// an unenrolled workstation keeps no sessions, so the helper can stop
		delete(a.st.Sessions, hsid)
		a.persistLocked()
		a.mu.Unlock()
		return api.RegisterSessionResponse{}, errNotEnrolled
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := c.RegisterSession(rctx, req)
	if err != nil {
		a.log.Printf("registering %s: %v", hsid, err)
		a.mu.Lock()
		defer a.mu.Unlock()
		if s, ok := a.st.Sessions[hsid]; ok {
			return registerResponseLocked(s), errNotRegistered
		}
		return api.RegisterSessionResponse{}, errNotRegistered
	}
	if private {
		p := true
		_, _ = c.UpdateSession(rctx, resp.Session.ID, api.UpdateSessionRequest{Private: &p})
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok = a.st.Sessions[hsid]
	if !ok {
		// ended while registering
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = c.EndSession(ctx, resp.Session.ID)
		}()
		return resp, nil
	}
	s.ServerID = resp.Session.ID
	s.SessionHandle = resp.Session.SessionHandle
	s.Rooms = resp.Rooms
	for _, r := range resp.Rooms {
		a.rooms[r.ID] = r
	}
	if resp.Preferences != nil {
		a.prefs = *resp.Preferences
	}
	a.persistLocked()
	a.syncMemLocked(s)
	a.kick()
	// who is online where it works, before the next heartbeat
	go a.refreshPresence(context.Background(), c)
	out := registerResponseLocked(s)
	// for the session start: what was warned about lately
	out.RecentWarnings, out.Preferences = resp.RecentWarnings, resp.Preferences
	return out, nil
}

// workDir is the directory the session works in now: the one its
// transcript recorded last, else the one it started in.
func (s *Session) workDir() string {
	if s.WorkDir != "" {
		return s.WorkDir
	}
	return s.Cwd
}

// sessionByServerIDLocked finds a session by its server id.
func (a *Agent) sessionByServerIDLocked(id string) *Session {
	for _, s := range a.st.Sessions {
		if s.ServerID == id && id != "" {
			return s
		}
	}
	return nil
}

// EndSession ends a session here and on the server.
func (a *Agent) EndSession(hsid string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.endSessionLocked(hsid)
}

// endSessionLocked is EndSession for a caller that holds a.mu; the server is
// told in the background.
func (a *Agent) endSessionLocked(hsid string) bool {
	// also of an unknown session: its registration may still be under way
	maps.DeleteFunc(a.ended, func(_ string, at time.Time) bool { return time.Since(at) >= lateAfterEnd })
	a.ended[hsid] = time.Now()
	s, ok := a.st.Sessions[hsid]
	if !ok {
		return false
	}
	// the end only queues: the capture loop reads what is left
	a.endMemLocked(s)
	delete(a.st.Sessions, hsid)
	a.touches.forget(hsid)
	a.st.Queue = filterItems(a.st.Queue, func(it *item) bool { return it.HSID != hsid })
	a.lastActive = time.Now()
	a.persistLocked()
	serverID := s.ServerID
	srv := a.srv
	if serverID != "" && srv != nil {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := srv.EndSession(ctx, serverID); err != nil {
				a.log.Printf("ending %s: %v", serverID, err)
			}
		}()
	}
	return true
}

func filterItems(items []*item, keep func(*item) bool) []*item {
	out := items[:0:0]
	for _, it := range items {
		if keep(it) {
			out = append(out, it)
		}
	}
	return out
}

// SetState records a session state a hook reported.
func (a *Agent) SetState(hsid string, st api.SessionState) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.st.Sessions[hsid]
	if !ok {
		return false
	}
	if st == api.StateEnded {
		return true
	}
	s.State, s.LastHook = st, time.Now()
	a.persistLocked()
	a.kick()
	return true
}

// serverIDOf returns a session's server id; ok is false for an unknown
// session.
func (a *Agent) serverIDOf(hsid string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.st.Sessions[hsid]
	if !ok {
		return "", false
	}
	return s.ServerID, true
}

// MarkStopped records a turn's end: the session is idle and its transcript
// has turns to capture.
func (a *Agent) MarkStopped(hsid string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.st.Sessions[hsid]
	if !ok {
		return false
	}
	s.State, s.LastHook = api.StateIdle, time.Now()
	a.markDirtyLocked(s, true)
	a.persistLocked()
	a.kick()
	return true
}

// SetPrivate makes a session private or public again. A private session's
// records are never captured, also after it is public again: capture
// resumes with the next turn.
func (a *Agent) SetPrivate(ctx context.Context, hsid string, private bool) error {
	a.mu.Lock()
	s, ok := a.st.Sessions[hsid]
	if !ok {
		a.mu.Unlock()
		return errUnknownSession
	}
	wasPrivate := s.Private
	if private {
		s.Private = true
		s.WorkingOn, s.WorkingOnBranch, s.ToldName = "", "", ""
		a.syncMemLocked(s)
	}
	a.mu.Unlock()
	if !private && wasPrivate {
		// read past what the session wrote while private
		if err := a.capture(hsid, captureSkip); err != nil && !errors.Is(err, errMemoryOff) {
			return err
		}
	}
	a.mu.Lock()
	s, ok = a.st.Sessions[hsid]
	if !ok {
		a.mu.Unlock()
		return errUnknownSession
	}
	s.Private = private
	a.syncMemLocked(s)
	serverID := s.ServerID
	a.persistLocked()
	a.mu.Unlock()
	if c := a.serverClient(); c != nil && serverID != "" {
		_, err := c.UpdateSession(ctx, serverID, api.UpdateSessionRequest{Private: &private})
		return err
	}
	return nil
}

var errUnknownSession = errors.New("unknown session")

// errPrivateSession refuses to keep what a private session's agent says it
// works on.
var errPrivateSession = errors.New("the session is private: nothing it works on is kept")

// tooLongError refuses what a session's agent says it works on for its
// length, in characters.
type tooLongError int

func (n tooLongError) Error() string {
	return fmt.Sprintf("the text is %d characters, at most %d are kept: say it as a short noun phrase of 2 to 6 words, "+
		"without ticket key or repository; what was set before stays", int(n), api.MaxWorkingOn)
}

// SetWorkingOn keeps what the session's agent says it works on, cleaned,
// with the branch it was said on, and publishes it at the next heartbeat,
// which it starts now; "" clears it. It returns the text kept. Text longer
// than api.MaxWorkingOn is refused and changes nothing.
func (a *Agent) SetWorkingOn(ctx context.Context, hsid, text string) (string, error) {
	text = api.CleanWorkingOn(text)
	if n := utf8.RuneCountInString(text); n > api.MaxWorkingOn {
		return "", tooLongError(n)
	}
	a.mu.Lock()
	s, ok := a.st.Sessions[hsid]
	if !ok {
		a.mu.Unlock()
		return "", errUnknownSession
	}
	dir := s.workDir()
	a.mu.Unlock()
	branch := branchIn(ctx, dir)
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok = a.st.Sessions[hsid]
	switch {
	case !ok:
		return "", errUnknownSession
	case s.Private:
		return "", errPrivateSession
	}
	s.WorkingOn, s.WorkingOnBranch, s.Nudged = text, branch, ""
	if text == "" {
		s.WorkingOnBranch = ""
	}
	a.persistLocked()
	select {
	case a.beatNow <- struct{}{}:
	default:
	}
	return text, nil
}

// ToolClaims returns the claims barcamp_working_on made for a session.
func (a *Agent) ToolClaims(hsid string) (map[string]time.Time, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.st.Sessions[hsid]
	if !ok {
		return nil, errUnknownSession
	}
	return maps.Clone(s.ToolClaims), nil
}

// SetToolClaims replaces the claims barcamp_working_on made for a session.
func (a *Agent) SetToolClaims(hsid string, claims map[string]time.Time) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.st.Sessions[hsid]
	if !ok {
		return errUnknownSession
	}
	s.ToolClaims = claims
	a.persistLocked()
	return nil
}

// Prompt marks the session busy for a prompt and returns, each once, the
// reminder its agent is due (workingOnNudge) and what its person is told of
// their own name for it (longNameNotice).
func (a *Agent) Prompt(ctx context.Context, hsid string) (api.HelperPromptResponse, error) {
	var resp api.HelperPromptResponse
	if !a.SetState(hsid, api.StateBusy) {
		return resp, errUnknownSession
	}
	resp.Text = a.takeUntold(hsid)
	shown := a.showsWorkingOn(ctx)
	a.mu.Lock()
	s, ok := a.st.Sessions[hsid]
	if !ok || !shown || s.Private {
		a.mu.Unlock()
		return resp, nil
	}
	in := nudgeInput{Shown: true, Agent: s.WorkingOn, AgentBranch: s.WorkingOnBranch, Nudged: s.Nudged}
	if ms, ok := a.mem.sessions[hsid]; ok {
		in.Custom, in.Title = ms.Cursor.CustomTitle, ms.Cursor.Title
	}
	if name := api.CleanWorkingOn(in.Custom); name != s.ToldName {
		if resp.Notice = longNameNotice(name); resp.Notice != "" {
			s.ToldName = name
			a.persistLocked()
		}
	}
	dir := s.workDir()
	a.mu.Unlock()
	in.Branch = branchIn(ctx, dir)
	key, text := workingOnNudge(in)
	if key == "" {
		return resp, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if s, ok := a.st.Sessions[hsid]; ok {
		s.Nudged = key
		a.persistLocked()
	}
	resp.Text = strings.TrimSpace(resp.Text + "\n" + text)
	return resp, nil
}

// showsWorkingOn reports whether an attribute shows what a session works on.
func (a *Agent) showsWorkingOn(ctx context.Context) bool {
	cfg := a.effectiveConfig(ctx, nil)
	return slices.ContainsFunc(cfg.attributes, func(at localAttribute) bool { return at.Source.Type == api.SourceWorkingOn })
}

// orphanAfter ends a session without a known process after this long
// without a hook.
const orphanAfter = 24 * time.Hour

// --- heartbeat ---------------------------------------------------------------

func (a *Agent) heartbeatLoop(ctx context.Context) {
	t := time.NewTicker(a.cfg.HeartbeatInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.beatNow:
		}
		a.heartbeat(ctx)
	}
}

func (a *Agent) heartbeat(ctx context.Context) {
	type beat struct {
		hsid, serverID, cwd, repo string
		attrs                     []api.Attribute
		state                     api.SessionState
	}
	var beats []beat
	var dead []string
	a.mu.Lock()
	if a.optOutLocked().Off {
		// switched off: the sessions end
		for hsid := range a.st.Sessions {
			dead = append(dead, hsid)
		}
		a.mu.Unlock()
		for _, hsid := range dead {
			a.EndSession(hsid)
		}
		if c := a.serverClient(); c != nil {
			a.refreshPreferences(ctx, c)
		}
		return
	}
	for _, s := range a.st.Sessions {
		if a.learnPIDLocked(s) {
			a.persistLocked()
		}
	}
	for hsid, s := range a.st.Sessions {
		// a session whose process is unknown ends after a day without a hook,
		// in case its SessionEnd hook never ran
		if (s.PID > 0 && !PIDAlive(s.PID)) || (s.PID == 0 && time.Since(s.LastHook) > orphanAfter) || a.leftLocked(s) {
			dead = append(dead, hsid)
			continue
		}
		if d := a.deliverers[s.Harness]; d != nil {
			if busy, known := d.Busy(s); known {
				s.State = api.StateIdle
				if busy {
					s.State = api.StateBusy
				}
			}
		}
		beats = append(beats, beat{hsid, s.ServerID, s.workDir(), s.Repo, s.Attributes, s.State})
	}
	a.mu.Unlock()
	for _, hsid := range dead {
		a.log.Printf("session %s: its process exited or left it", hsid)
		a.EndSession(hsid)
	}
	c := a.serverClient()
	if c == nil {
		return
	}
	a.refreshPreferences(ctx, c)
	for _, b := range beats {
		if b.serverID == "" {
			_, _ = a.registerWithServer(ctx, b.hsid, b.cwd)
			continue
		}
		repo, attrs, standing := a.describe(ctx, c, b.hsid, b.cwd)
		st := b.state
		// the standing scopes each time: the server records them in the
		// background, where a provider may fail
		req := api.UpdateSessionRequest{State: &st, Scopes: &standing}
		changed := repo != b.repo || !slices.Equal(attrs, b.attrs)
		if changed {
			req.Repo, req.Attributes = &repo, &attrs
		}
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		updated, err := c.UpdateSession(rctx, b.serverID, req)
		cancel()
		if err != nil {
			a.log.Printf("heartbeat %s: %v", b.serverID, err)
			if client.StatusOf(err) == http.StatusNotFound {
				// the server forgot the session; register it again
				a.mu.Lock()
				if s, ok := a.st.Sessions[b.hsid]; ok {
					s.ServerID = ""
				}
				a.mu.Unlock()
			}
			continue
		}
		a.mu.Lock()
		if s, ok := a.st.Sessions[b.hsid]; ok && s.ServerID == b.serverID && (changed || s.SessionHandle != updated.SessionHandle) {
			s.SessionHandle = updated.SessionHandle
			s.Repo, s.Attributes = repo, attrs
			a.persistLocked()
		}
		a.mu.Unlock()
	}
	a.refreshRooms(ctx, c)
	a.refreshPresence(ctx, c)
}

// refreshPresence counts who is online at the sessions' repositories and
// tickets, one request for each, whoever works there. Presence events reach
// only members of a room, so the counts are polled. A place the server does
// not answer for keeps its count, unless the server, one before 0.18.0, has
// none to give.
func (a *Agent) refreshPresence(ctx context.Context, c *client.Client) {
	// the session that asks: its repository may read a ticket, so one with a
	// repository, and the same one each time
	a.mu.Lock()
	sessions := slices.SortedFunc(maps.Values(a.st.Sessions), func(x, y *Session) int {
		return cmp.Or(cmp.Compare(y.Repo, x.Repo), cmp.Compare(x.ServerID, y.ServerID))
	})
	asker := map[api.StatusPlace]string{}
	for _, s := range sessions {
		for _, p := range s.places() {
			if s.ServerID != "" && asker[p] == "" {
				asker[p] = s.ServerID
			}
		}
	}
	a.mu.Unlock()
	online := map[api.StatusPlace]int{}
	for p, id := range asker {
		q := url.Values{"session": {id}}
		if p.Kind == api.ScopeTicket {
			q.Set("ticket", p.Key)
		} else {
			q.Set("repo", p.Key)
		}
		var present []api.Presence
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := c.Do(rctx, http.MethodGet, "/api/v1/presence?"+q.Encode(), nil, &present, nil)
		cancel()
		switch {
		case err == nil:
			online[p] = len(present)
		case client.StatusOf(err) != http.StatusNotFound:
			a.mu.Lock()
			online[p] = a.online[p]
			a.mu.Unlock()
		}
	}
	a.mu.Lock()
	a.online = online
	a.mu.Unlock()
}

// refreshRooms updates the online counts of the sessions' rooms.
func (a *Agent) refreshRooms(ctx context.Context, c *client.Client) {
	a.mu.Lock()
	any := false
	for _, s := range a.st.Sessions {
		any = any || len(s.Rooms) > 0
	}
	a.mu.Unlock()
	if !any {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rooms, err := c.Rooms(rctx)
	if err != nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, r := range rooms {
		a.rooms[r.ID] = r
	}
	for _, s := range a.st.Sessions {
		for i, r := range s.Rooms {
			if fresh, ok := a.rooms[r.ID]; ok {
				s.Rooms[i] = fresh
			}
		}
	}
}

// --- events ------------------------------------------------------------------

func (a *Agent) streamLoop(ctx context.Context) {
	for ctx.Err() == nil {
		c := a.serverClient()
		if c == nil {
			select {
			case <-ctx.Done():
				return
			case <-a.credWake:
			case <-time.After(30 * time.Second):
			}
			continue
		}
		sctx, drop := context.WithCancel(ctx)
		a.mu.Lock()
		cursor := a.st.Cursor
		a.dropStream = drop
		a.mu.Unlock()
		err := c.Stream(sctx, client.StreamOptions{
			LastEventID: cursor,
			OnEvent:     func(ev api.Event) error { a.handleEvent(ctx, c, ev); return nil },
			OnResync:    func() { a.resync(ctx, c) },
			OnConnected: func(v bool) {
				a.mu.Lock()
				a.connected = v
				a.mu.Unlock()
				if v {
					// inbox.changed only tells changes from here on
					a.mu.Lock()
					a.recountLocked()
					a.mu.Unlock()
					go a.refreshInbox(sctx, c)
					go a.refreshPreferences(sctx, c)
				}
			},
			MinBackoff: a.cfg.StreamMinBackoff,
			MaxBackoff: a.cfg.StreamMaxBackoff,
			KeepAlive:  a.cfg.KeepAlive,
		})
		dropped := sctx.Err() != nil
		drop()
		if ctx.Err() != nil {
			return
		}
		if dropped {
			continue // the credential changed
		}
		a.log.Printf("event stream stopped: %v", err)
		select {
		case <-ctx.Done():
			return
		case <-a.credWake:
		case <-time.After(60 * time.Second):
		}
	}
}

// refreshInbox reads the size of the person's inbox.
func (a *Agent) refreshInbox(ctx context.Context, c *client.Client) {
	if size, ok := a.readInbox(ctx, c, ""); ok {
		a.mu.Lock()
		a.inbox = size
		a.mu.Unlock()
	}
}

// readInbox counts the person's inbox, or with a server session id what
// waits for that session: its questions and the person's held turns.
func (a *Agent) readInbox(ctx context.Context, c *client.Client, session string) (inboxSize, bool) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	path := "/api/v1/me/inbox"
	if session != "" {
		path += "?session=" + url.QueryEscape(session)
	}
	var inbox api.Inbox
	if err := c.Do(ctx, http.MethodGet, path, nil, &inbox, nil); err != nil {
		if client.StatusOf(err) != http.StatusNotFound {
			a.log.Printf("reading the inbox: %v", err)
		}
		return inboxSize{}, false
	}
	size := inboxSize{forYou: inbox.Count}
	for _, item := range inbox.Items {
		switch {
		case item.Type == api.InboxHeldTurn:
			size.heldTurns++
		case session != "" && item.ToSessionID != "" && item.ToSessionID != session:
			// it only mentions this session, whose mod does not list it
			size.forYou--
		}
	}
	size.heldTurns = min(size.heldTurns, size.forYou)
	return size, true
}

// recountLocked makes the next status of every session ask the server again.
func (a *Agent) recountLocked() {
	for _, s := range a.st.Sessions {
		s.checkedAt = time.Time{}
	}
}

// resync runs after the cursor expired: events were lost, so the cursor
// restarts and room online counts are read again. Unacknowledged wake
// deliveries come again on the new stream.
func (a *Agent) resync(ctx context.Context, c *client.Client) {
	a.mu.Lock()
	a.st.Cursor = 0
	a.persistLocked()
	a.mu.Unlock()
	a.refreshRooms(ctx, c)
	a.refreshPresence(ctx, c)
}

// source looks up the author's harness for the notice, outside the lock.
func (a *Agent) source(ctx context.Context, c *client.Client, m *api.Message) Source {
	src := Source{Person: m.Author.DisplayName, Direct: m.Direct}
	if src.Person == "" {
		src.Person = m.Author.Person
	}
	if about := cmp.Or(m.About, m.Scope); about != nil {
		src.About = plain(about.Ref(""), 200)
	}
	if m.Author.SessionID == "" {
		return src
	}
	a.mu.Lock()
	author, haveAuthor := a.authors[m.Author.SessionID]
	a.mu.Unlock()
	lctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if !haveAuthor {
		if s, err := c.GetSession(lctx, m.Author.SessionID); err == nil {
			author, haveAuthor = s, true
			a.mu.Lock()
			a.authors[s.ID] = s
			a.mu.Unlock()
		}
	}
	src.Harness = "agent"
	if haveAuthor {
		src.Harness = author.Harness
	}
	return src
}

func deliveryKey(messageID, serverID string, retraction bool) string {
	if retraction {
		return "retract|" + messageID + "|" + serverID
	}
	return messageID + "|" + serverID
}

func (a *Agent) handleEvent(ctx context.Context, c *client.Client, ev api.Event) {
	var src Source
	if ev.Type == api.EventMessageCreated && ev.Message != nil && len(ev.Deliveries) > 0 {
		src = a.source(ctx, c, ev.Message)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if ev.Seq > a.st.Cursor {
		a.st.Cursor = ev.Seq
	}
	switch ev.Type {
	case api.EventMessageCreated:
		if ev.Message == nil {
			break
		}
		for _, d := range ev.Deliveries {
			s := a.sessionByServerIDLocked(d.SessionID)
			if s == nil || d.Urgency == api.UrgencyNone || d.Urgency == "" {
				continue
			}
			key := deliveryKey(ev.Message.ID, d.SessionID, false)
			if _, done := a.st.Journal[key]; done || a.queuedLocked(key) || a.inflight[key] {
				// a re-sent delivery: never hand it over twice; the ack loop
				// acknowledges what the transcript confirmed
				continue
			}
			a.st.Queue = append(a.st.Queue, &item{
				Key: key, MessageID: ev.Message.ID, HSID: s.HarnessSessionID, ServerID: d.SessionID,
				Urgency: d.Urgency, Reason: d.Reason, Text: WakeNotice(*ev.Message, src), Marker: MessageMarker(ev.Message.ID), Source: src,
			})
		}
		a.kick()
	case api.EventMessageRetracted:
		a.retractLocked(ev.MessageID)
	case api.EventMessagesRead:
		a.dropReadLocked(ev.SessionID, ev.MessageIDs)
	case api.EventRoomClosed:
		for _, s := range a.st.Sessions {
			s.Rooms = filterRooms(s.Rooms, ev.RoomID)
		}
		delete(a.rooms, ev.RoomID)
	case api.EventTurnQuarantined, api.EventTurnReleased, api.EventTurnDeleted:
		a.turnEventLocked(ev)
	case api.EventInboxChanged:
		if ev.Count != nil {
			a.inbox.forYou = *ev.Count
			a.inbox.heldTurns = min(a.inbox.heldTurns, *ev.Count)
		}
		a.recountLocked()
		// the event counts everything; the inbox says how much of it is held turns
		go a.refreshInbox(ctx, c)
	}
	a.persistLocked()
}

func filterRooms(rooms []api.Room, drop string) []api.Room {
	out := rooms[:0:0]
	for _, r := range rooms {
		if r.ID != drop {
			out = append(out, r)
		}
	}
	return out
}

func (a *Agent) queuedLocked(key string) bool {
	for _, it := range a.st.Queue {
		if it.Key == key {
			return true
		}
	}
	return false
}

// dropReadLocked drops the queued deliveries of messages that a session
// read through a history: the server counts them as delivered.
// Without a session id the read counts for every session.
func (a *Agent) dropReadLocked(sessionID string, messageIDs []string) {
	read := map[string]bool{}
	for _, id := range messageIDs {
		read[id] = true
	}
	a.st.Queue = filterItems(a.st.Queue, func(it *item) bool {
		return it.Retraction || !read[it.MessageID] || (sessionID != "" && it.ServerID != sessionID)
	})
}

// retractLocked drops undelivered copies of a message and queues a notice
// for every session that already got it.
func (a *Agent) retractLocked(messageID string) {
	a.st.Queue = filterItems(a.st.Queue, func(it *item) bool { return it.Retraction || it.MessageID != messageID })
	for _, e := range a.st.Journal {
		if e.Retraction || e.MessageID != messageID {
			continue
		}
		s, ok := a.st.Sessions[e.HSID]
		if !ok {
			continue
		}
		key := deliveryKey(messageID, e.ServerID, true)
		if _, done := a.st.Journal[key]; done || a.queuedLocked(key) {
			continue
		}
		a.st.Queue = append(a.st.Queue, &item{
			Key: key, MessageID: messageID, HSID: s.HarnessSessionID, ServerID: e.ServerID, Urgency: api.UrgencyBoundary,
			Text: FrameRetraction(messageID, e.Source), Marker: RetractionMarker(messageID), Retraction: true, Source: e.Source,
		})
	}
	a.kick()
}

// --- delivery ----------------------------------------------------------------

func (a *Agent) deliveryLoop(ctx context.Context) {
	t := time.NewTicker(a.cfg.Tick)
	defer t.Stop()
	for {
		a.deliverReady(ctx)
		a.confirmAndAck(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.wake:
		}
	}
}

// pushable decides whether an item goes through Push now.
func pushable(d Deliverer, s *Session, it *item) bool {
	busy := s.State == api.StateBusy
	if b, known := d.Busy(s); known {
		busy = b
	}
	if d.HookRoute() {
		// a busy session takes it at its next hook; an idle one is woken
		return it.Urgency == api.UrgencyWake && !busy
	}
	switch it.Urgency {
	case api.UrgencyWake:
		return true
	case api.UrgencyBoundary:
		// the inbox is read between tool calls; an idle session is not woken
		return busy
	}
	return false
}

// claimLocked records that an item is handed over now, before it is.
func (a *Agent) claimLocked(it *item, transcript string) {
	a.noteArrivalLocked(it)
	a.st.Journal[it.Key] = &journalEntry{
		MessageID: it.MessageID, HSID: it.HSID, ServerID: it.ServerID, State: journalSent, Retraction: it.Retraction,
		Marker: it.Marker, Transcript: transcript, Offset: transcriptSize(transcript), Source: it.Source, SentAt: time.Now(),
	}
}

func (a *Agent) deliverReady(ctx context.Context) {
	type job struct {
		it *item
		s  Session
		d  Deliverer
	}
	var jobs []job
	now := time.Now()
	a.mu.Lock()
	keep := a.st.Queue[:0:0]
	for _, it := range a.st.Queue {
		s, ok := a.st.Sessions[it.HSID]
		if !ok {
			continue // the session ended
		}
		d := a.deliverers[s.Harness]
		if d == nil || it.Urgency == api.UrgencyNone {
			continue
		}
		if it.NextAt.After(now) || !pushable(d, s, it) {
			keep = append(keep, it)
			continue
		}
		a.claimLocked(it, d.Transcript(s))
		a.inflight[it.Key] = true
		jobs = append(jobs, job{it, *s, d})
	}
	a.st.Queue = keep
	if len(jobs) > 0 {
		a.persistLocked()
	}
	a.mu.Unlock()

	for _, j := range jobs {
		pctx, cancel := context.WithTimeout(ctx, 40*time.Second)
		err := j.d.Push(pctx, &j.s, j.it.MessageID, j.it.Text)
		cancel()
		a.mu.Lock()
		delete(a.inflight, j.it.Key)
		if err != nil {
			// nothing was handed over: release the claim and retry later
			delete(a.st.Journal, j.it.Key)
			delete(a.st.Arrivals, j.it.Key)
			j.it.Attempts++
			backoff := a.cfg.MinBackoff << min(j.it.Attempts-1, 16)
			if backoff > a.cfg.MaxBackoff || backoff <= 0 {
				backoff = a.cfg.MaxBackoff
			}
			j.it.NextAt = time.Now().Add(backoff)
			if _, alive := a.st.Sessions[j.it.HSID]; alive {
				a.st.Queue = append(a.st.Queue, j.it)
			}
			a.log.Printf("delivering %s to %s (attempt %d): %v", j.it.MessageID, j.it.HSID, j.it.Attempts, err)
		}
		a.persistLocked()
		a.mu.Unlock()
	}
}

// TakeAtBoundary hands a session's waiting messages to its turn boundary
// hook, for harnesses whose busy sessions take messages there.
func (a *Agent) TakeAtBoundary(hsid, event string) (api.HelperBoundaryResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.st.Sessions[hsid]
	if !ok {
		return api.HelperBoundaryResponse{}, errUnknownSession
	}
	s.LastHook = time.Now()
	switch event {
	case api.BoundaryPostToolUse:
		s.State = api.StateBusy
	case api.BoundaryStop:
		s.State = api.StateIdle
		a.markDirtyLocked(s, true)
	default:
		return api.HelperBoundaryResponse{}, fmt.Errorf("unknown boundary event %q", event)
	}
	d := a.deliverers[s.Harness]
	var resp api.HelperBoundaryResponse
	if d == nil || !d.HookRoute() {
		a.persistLocked()
		return resp, nil
	}
	var texts []string
	a.st.Queue = filterItems(a.st.Queue, func(it *item) bool {
		if it.HSID != hsid || it.Urgency == api.UrgencyNone {
			return true
		}
		a.claimLocked(it, d.Transcript(s))
		texts = append(texts, it.Text)
		resp.MessageIDs = append(resp.MessageIDs, it.MessageID)
		return false
	})
	resp.Text = strings.Join(texts, "\n\n")
	if resp.Text != "" && event == api.BoundaryStop {
		// the Stop hook continues the turn with these messages
		s.State = api.StateBusy
	}
	a.persistLocked()
	a.kick()
	return resp, nil
}

func (a *Agent) confirmAndAck(ctx context.Context) {
	type ack struct{ key, messageID, serverID string }
	var acks []ack
	a.mu.Lock()
	changed := false
	for key, e := range a.st.Journal {
		switch e.State {
		case journalSent:
			if a.confirmLocked(key, e) {
				changed = true
			} else if time.Since(e.SentAt) > a.cfg.ConfirmWindow {
				a.log.Printf("delivery %s to %s never showed in the transcript; not sending it again", e.MessageID, e.HSID)
				e.State, changed = journalInDoubt, true
			}
		}
		if e.State == journalConfirmed {
			if e.Retraction {
				e.State, changed = journalAcked, true
				continue
			}
			acks = append(acks, ack{key, e.MessageID, e.ServerID})
		}
		if time.Since(e.SentAt) > 48*time.Hour {
			delete(a.st.Journal, key)
			changed = true
		}
	}
	if changed {
		a.persistLocked()
	}
	a.mu.Unlock()
	if len(acks) == 0 {
		return
	}
	c := a.serverClient()
	if c == nil {
		return
	}
	for _, k := range acks {
		actx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := c.AckDelivery(actx, k.messageID, k.serverID)
		cancel()
		if err != nil {
			a.log.Printf("acknowledging %s: %v", k.messageID, err)
			// the server forgets a deleted message's deliveries: there is
			// nothing left to acknowledge
			if client.CodeOf(err) != "not_found" {
				continue
			}
		}
		a.mu.Lock()
		if e, ok := a.st.Journal[k.key]; ok {
			e.State = journalAcked
		}
		a.persistLocked()
		a.mu.Unlock()
	}
}

// --- status ------------------------------------------------------------------

// Status returns the status object for a session; hsid "" gives the
// helper's connection only.
func (a *Agent) Status(hsid string) HelperStatus {
	st := a.status(hsid)
	if hsid != "" && a.showsWorkingOn(context.Background()) {
		st.SubtitleLimit = api.MaxWorkingOn
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.prefs != (Preferences{}) {
		p := a.prefs
		st.Preferences = &p
	}
	return HelperStatus{Status: st, OptOut: a.optOutLocked(), Version: a.cfg.Version}
}

func (a *Agent) status(hsid string) api.Status {
	a.serverClient() // loads a credential stored since the last call
	a.mu.Lock()
	defer a.mu.Unlock()
	st := api.Status{
		Connected: a.connected,
		Rooms:     []api.StatusRoom{},
		Memory:    api.MemoryStatus{State: api.MemoryOff, QuarantinedTurns: []int64{}},
		Enrolment: a.enrolStatusLocked(),
		ForYou:    a.inbox.forYou,
		HeldTurns: a.inbox.heldTurns,
	}
	if a.cred != nil {
		st.Server = a.cred.Server
	}
	s, ok := a.st.Sessions[hsid]
	if !ok {
		return st
	}
	st.SessionID = s.ServerID
	st.SessionHandle, st.SessionTicket = s.SessionHandle, api.Ticket(s.Attributes)
	st.Talking, st.Waiting = s.exchanges.Talking, s.exchanges.Waiting
	st.Decisions = s.exchanges.Decisions
	st.ForYou, st.HeldTurns = s.inbox.forYou, s.inbox.heldTurns
	if st.Connected && s.ServerID != "" && time.Since(s.checkedAt) > 10*time.Second {
		s.checkedAt = time.Now()
		go a.refreshCounts(hsid, s.ServerID, s.checkedAt)
	}
	for _, r := range s.Rooms {
		st.Rooms = append(st.Rooms, api.StatusRoom{ID: r.ID, Kind: r.Kind, Key: r.Key, Online: r.Online})
	}
	for _, p := range s.places() {
		p.Online = a.online[p]
		st.Places = append(st.Places, p)
		st.Online = max(st.Online, p.Online)
	}
	st.Memory = a.memoryStatusLocked(s)
	return st
}

// places are the repository and the ticket the session works in, without
// their online counts.
func (s *Session) places() []api.StatusPlace {
	var out []api.StatusPlace
	if s.Repo != "" {
		out = append(out, api.StatusPlace{Kind: api.ScopeRepo, Key: s.Repo})
	}
	if t := api.Ticket(s.Attributes); t != "" {
		out = append(out, api.StatusPlace{Kind: api.ScopeTicket, Key: t})
	}
	return out
}

// Resolve finds the session of a caller by harness session id, one of its
// ancestor processes or Claude Code inbox socket.
func (a *Agent) Resolve(hsid, inbox string, pids []int) (api.HelperSession, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var found *Session
	if s, ok := a.st.Sessions[hsid]; ok && hsid != "" {
		found = s
	}
	// the nearest ancestor that runs sessions decides; when it runs several
	// (a shared Codex app-server), the session whose hook ran last is the
	// best guess, marked ambiguous
	ambiguous := false
	for _, pid := range pids {
		if found != nil {
			break
		}
		if pid <= 0 {
			continue
		}
		var matches []*Session
		for _, s := range a.st.Sessions {
			if s.PID == pid {
				matches = append(matches, s)
			}
		}
		// a Claude Code process runs the one session its registry entry names:
		// while the helper does not know that one, no other stands in for it
		codex := slices.ContainsFunc(matches, func(s *Session) bool { return s.Harness != api.HarnessClaudeCode })
		if e, ok := a.claudeEntryOf(pid); ok && !codex {
			if found, ok = a.st.Sessions[e.SessionID]; !ok {
				return api.HelperSession{}, false
			}
			break
		}
		for _, m := range matches {
			if found == nil || m.LastHook.After(found.LastHook) {
				found = m
			}
		}
		ambiguous = len(matches) > 1
	}
	for _, s := range a.st.Sessions {
		if found != nil {
			break
		}
		if inbox != "" && s.InboxSocket == inbox {
			found = s
		}
	}
	if found == nil {
		return api.HelperSession{}, false
	}
	return found.helper(ambiguous), true
}

// ResolveDir finds the session that works in dir, a repository's top
// level: of the registered sessions whose working directory is dir or
// below it, the one whose hook ran last.
func (a *Agent) ResolveDir(dir string) (api.HelperSession, bool) {
	dir = filepath.Clean(dir)
	a.mu.Lock()
	defer a.mu.Unlock()
	var found *Session
	for _, s := range a.st.Sessions {
		if s.ServerID == "" || s.Cwd == "" {
			continue
		}
		cwd := filepath.Clean(s.Cwd)
		if cwd != dir && !strings.HasPrefix(cwd, dir+string(filepath.Separator)) {
			continue
		}
		if found == nil || s.LastHook.After(found.LastHook) {
			found = s
		}
	}
	if found == nil {
		return api.HelperSession{}, false
	}
	return found.helper(false), true
}

// helper returns the helper API's view of the session.
func (s *Session) helper(ambiguous bool) api.HelperSession {
	return api.HelperSession{
		Harness: s.Harness, HarnessSessionID: s.HarnessSessionID, SessionID: s.ServerID, SessionHandle: s.SessionHandle,
		Repo: s.Repo, Attributes: append([]api.Attribute{}, s.Attributes...), State: s.State, Private: s.Private,
		Ambiguous: ambiguous,
	}
}

// noteJoined and noteLeft keep a session's room list current after the MCP
// tools join or leave rooms.
func (a *Agent) noteJoined(serverID string, room api.Room) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rooms[room.ID] = room
	if s := a.sessionByServerIDLocked(serverID); s != nil {
		s.Rooms = append(filterRooms(s.Rooms, room.ID), room)
		a.persistLocked()
	}
}

func (a *Agent) noteLeft(serverID, roomID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s := a.sessionByServerIDLocked(serverID); s != nil {
		s.Rooms = filterRooms(s.Rooms, roomID)
		a.persistLocked()
	}
}

// refreshCounts reads what the server counts for a session. It runs beside
// the status, which stays local even when the network is slow.
func (a *Agent) refreshCounts(hsid, id string, at time.Time) {
	c := a.serverClient()
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out api.Exchanges
	// an older server has no exchanges, but counts the inbox
	exchangesErr := c.Do(ctx, "GET", "/api/v1/sessions/"+id+"/exchanges?summary=1", nil, &out, nil)
	size, counted := a.readInbox(ctx, c, id)
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.st.Sessions[hsid]
	// a later read may have finished first
	if s == nil || s.ServerID != id || at.Before(s.readAt) {
		return
	}
	s.readAt = at
	if exchangesErr == nil {
		s.exchanges = out
	}
	if counted {
		s.inbox = size
	}
}
