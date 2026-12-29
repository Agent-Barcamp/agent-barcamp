// Package web is the server's web UI: pages rendered on the server with
// html/template, a little htmx for live parts, and OIDC sign-in with the
// authorization code flow and PKCE.
//
// The pages read and write only through the server's API handler, called in
// process as the signed-in person, so every permission check stays in one
// place and features the API answers with 501 show as not available.
package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

// HTMXVersion is the vendored htmx release, part of its file name so that
// browsers cache it for good.
const HTMXVersion = "2.0.11"

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// Cookie names. The __Host- prefix makes browsers insist on Secure, Path=/
// and no Domain, so no other host can set them.
const (
	sessionCookie = "__Host-barcamp_session"
	stateCookie   = "__Host-barcamp_auth"
)

// purposeState seals the sign-in state cookie.
const purposeState = "web-sign-in-state"

// maxForm limits form bodies.
const maxForm = 256 << 10

// Retention is one row of the retention overview.
type Retention struct {
	Item string
	Kept string
}

// Config configures the web UI.
type Config struct {
	// Client signs people in.
	Client *auth.Client
	// Sealer seals the sign-in state cookie and refresh tokens.
	Sealer *auth.Sealer
	Store  *store.Store
	// API is the server's API handler; pages call it in process.
	API http.Handler
	// SessionTTL is how long a sign-in lasts.
	SessionTTL time.Duration
	// Signals says when events may have changed what a page shows; nil
	// leaves live updates to polling.
	Signals Signals
	// EventPoll is how often live updates look without a signal.
	EventPoll time.Duration
	// Freshness decides whether a session's groups still count.
	Freshness auth.Freshness
	// Group may use the web UI; empty admits every signed-in person.
	Group string
	// AdminsGroup sees the admin page.
	AdminsGroup string
	// Retention is shown on the admin page.
	Retention []Retention
	Log       *slog.Logger
}

// Web serves the UI.
type Web struct {
	cfg   Config
	pages map[string]*template.Template
}

// pageNames are the templates in templates/ besides layout.html and
// partials.html.
var pageNames = []string{"home", "thread", "sessions", "session", "responsibilities", "search", "me", "admin", "message"}

// New parses the templates and returns the UI.
func New(cfg Config) (*Web, error) {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	base, err := template.New("layout.html").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/partials.html")
	if err != nil {
		return nil, err
	}
	w := &Web{cfg: cfg, pages: map[string]*template.Template{}}
	for _, name := range pageNames {
		t, err := template.Must(base.Clone()).ParseFS(templateFS, "templates/"+name+".html")
		if err != nil {
			return nil, fmt.Errorf("template %s: %w", name, err)
		}
		w.pages[name] = t
	}
	return w, nil
}

// holdsWord says what a session does with a scope.
func holdsWord(k api.ResponsibilityKind) string {
	switch k {
	case api.Claims:
		return "claims"
	case api.WorkingOn:
		return "works on"
	case api.Reviewing:
		return "reviews"
	case api.WaitingOn:
		return "waits on"
	}
	return string(k)
}

var funcs = template.FuncMap{
	"when":  when,
	"iso":   func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
	"date":  func(t time.Time) string { return t.UTC().Format("2006-01-02") },
	"ago":   func(t time.Time) string { return ago(time.Now(), t) },
	"stamp": func(t time.Time) string { return stamp(time.Now(), t) },
	"short": func(id string) string {
		if len(id) > 8 {
			return id[:8]
		}
		return id
	},
	"glyph":     func(k api.MessageKind) string { return kindGlyphs[k] },
	"agent":     agentName,
	"who":       who,
	"state":     stateWord,
	"holds":     holdsWord,
	"relation":  func(k api.ResponsibilityKind) string { return relationWords[k] },
	"scopeWord": func(k api.ScopeKind) string { return scopeWords[k] },
	"ticket":    api.Ticket,
	"scopeLink": scopeLink,
	"scopeName": scopeName,
	"marks":     marks,
	"markdown":  markdown,
	"plain":     plain,
	"counts":    counts,
	"duration":  duration,
	"preview":   preview,
	"rest":      rest,
	"lines":     lines,
	"add":       func(a, b int) int { return a + b },
	"msgctx":    func(m messageView, csrf, ret string) msgCtx { return msgCtx{messageView: m, CSRF: csrf, Return: ret} },
	"kindLabel": func(k api.MessageKind) string { return kindLabels[k] },
	"ruleName":  ruleName,
	"plural":    plural,
	"count":     count,
	"timeline":  func(session string, e []indexEntry) timelineCtx { return timelineCtx{Session: session, Entries: e} },
	"clock":     func(t time.Time) string { return t.UTC().Format("15:04") },
	"day":       func(t time.Time) string { return t.UTC().Format("Monday, 2 January 2006") },
}

// kindLabels name message kinds in badges, in the composer's words.
var kindLabels = map[api.MessageKind]string{
	api.KindQuestion: "Ask", api.KindAnswer: "Answer", api.KindWarning: "Warning", api.KindNote: "Note",
}

// ruleNames say in plain words what the secret scan's common rules found.
var ruleNames = map[string]string{
	"generic-api-key": "an API key", "aws-access-token": "an AWS access key", "private-key": "a private key",
	"github-pat": "a GitHub token", "github-fine-grained-pat": "a GitHub token", "gitlab-pat": "a GitLab token",
	"slack-bot-token": "a Slack token", "slack-user-token": "a Slack token", "jwt": "a signed token (JWT)",
	"password": "a password", "stripe-access-token": "a Stripe key", "gcp-api-key": "a Google Cloud key",
}

// count writes a count with its noun: "no summaries", "1 message",
// "3 messages".
func count(n int64, noun string) string {
	many := noun + "s"
	if strings.HasSuffix(noun, "y") {
		many = strings.TrimSuffix(noun, "y") + "ies"
	}
	switch n {
	case 0:
		return "no " + many
	case 1:
		return "1 " + noun
	}
	return strconv.FormatInt(n, 10) + " " + many
}

// ruleName says what a scan rule found, in words.
func ruleName(rule string) string {
	if n, ok := ruleNames[strings.ToLower(rule)]; ok {
		return n
	}
	return "something like " + strings.ReplaceAll(rule, "-", " ")
}

// kindGlyphs mark message kinds as the status line and the pane do.
var kindGlyphs = map[api.MessageKind]string{
	api.KindQuestion: "?", api.KindAnswer: "=", api.KindWarning: "!", api.KindNote: "·",
}

// when is the absolute time people see on hover; the page's script
// replaces it with the reader's local time.
func when(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }

// stamp is the time of day in UTC, with the day when it is not today.
func stamp(now, t time.Time) string {
	now, t = now.UTC(), t.UTC()
	switch {
	case t.Format(time.DateOnly) == now.Format(time.DateOnly):
		return t.Format("15:04 UTC")
	case t.Year() == now.Year():
		return t.Format("2 Jan 15:04 UTC")
	}
	return t.Format("2 Jan 2006 15:04 UTC")
}

// ago says how long before now t was, in words: "4 min ago", "yesterday";
// beyond a month, the date.
func ago(now, t time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	case d < 48*time.Hour:
		return "yesterday"
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
	return t.UTC().Format("2 Jan 2006")
}

// agentNames name the harnesses as people know them.
var agentNames = map[api.Harness]string{
	api.HarnessClaudeCode: "Claude Code", api.HarnessCodex: "Codex", api.HarnessA2A: "In-cluster agent",
}

func agentName(h api.Harness) string {
	if n, ok := agentNames[h]; ok {
		return n
	}
	return string(h)
}

// stateWord names a session state for people.
func stateWord(s api.SessionState) string {
	if s == api.StateEnded {
		return "stopped"
	}
	return string(s)
}

// who names a person: their display name, else their subject.
func who(p api.Principal) string {
	if p.DisplayName != "" {
		return p.DisplayName
	}
	return p.Person
}

// msgCtx is what the message partial needs.
type msgCtx struct {
	messageView
	CSRF   string
	Return string
}

// messagesCtx renders a run of messages.
type messagesCtx struct {
	Messages     []messageView
	CSRF, Return string
}

type viewer struct {
	ID    auth.Identity
	CSRF  string
	Admin bool
	// idHash is the session cookie's SHA-256.
	idHash []byte
}

type pageHandler func(http.ResponseWriter, *http.Request, *viewer)

// Handler returns the UI with the API handler mounted at /api/, /healthz
// and /readyz.
func (w *Web) Handler() http.Handler {
	apiHandler := w.cfg.API
	pages := http.NewServeMux()
	page := func(pattern string, h pageHandler) { pages.Handle(pattern, w.signedIn(h)) }
	static, _ := fs.Sub(staticFS, "static")
	pages.Handle("GET /static/", http.StripPrefix("/static/", cacheStatic(http.FileServerFS(static))))
	// Browsers ask for /favicon.ico whatever the page links.
	pages.HandleFunc("GET /favicon.ico", func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "image/svg+xml")
		http.ServeFileFS(rw, r, static, "favicon.svg")
	})
	pages.HandleFunc("GET /auth/login", w.handleLogin)
	pages.HandleFunc("GET /auth/callback", w.handleCallback)
	pages.HandleFunc("GET /signed-out", w.handleSignedOut)
	page("POST /auth/logout", w.handleLogout)

	page("GET /{$}", w.handleHome)
	page("POST /inbox/{id}/dismiss", w.handleDismiss)
	page("POST /inbox/{id}/restore", w.handleRestore)
	// Links to the rooms of the UI before 0.18.0 live on in messages,
	// tickets and agents' transcripts.
	moved := func(pattern string, to func(*http.Request) string) {
		pages.HandleFunc(pattern, func(rw http.ResponseWriter, r *http.Request) {
			http.Redirect(rw, r, to(r), http.StatusMovedPermanently)
		})
	}
	moved("GET /rooms", func(*http.Request) string { return "/responsibilities" })
	moved("GET /rooms/{id}/threads/{msg}", func(r *http.Request) string { return messageLink(r.PathValue("msg")) })
	// The room is not looked up, so the link tells nobody whether there was
	// one.
	moved("GET /rooms/{id}", func(r *http.Request) string {
		if msg := r.URL.Query().Get("thread"); msg != "" {
			return messageLink(msg)
		}
		return "/responsibilities"
	})
	page("GET /presence", w.handlePresence)
	page("GET /events", w.handleEvents)
	pages.HandleFunc("GET /auth/state", w.handleSignInState)

	page("GET /messages/{id}", w.handleThread)
	page("GET /messages/{id}/since", w.handleSince)
	page("POST /messages/{id}/delete", w.handleDeleteMessage)
	page("GET /sessions", w.handleSessions)
	page("GET /sessions/{id}", w.handleSession)
	page("POST /sessions/{id}/turns/{seq}/release", w.sessionAction("POST", "/turns/{seq}/release", nil))
	page("POST /sessions/{id}/turns/{seq}/delete", w.sessionAction("DELETE", "/turns/{seq}", nil))
	page("POST /sessions/{id}/transcript/delete", w.sessionAction("DELETE", "/transcript", nil))
	page("POST /sessions/{id}/pin", w.sessionAction("PUT", "/pin", pinBody))
	page("POST /sessions/{id}/unpin", w.sessionAction("DELETE", "/pin", nil))
	page("POST /sessions/{id}/purge", w.handlePurgeSession)
	page("GET /responsibilities", w.handleResponsibilities)
	page("GET /search", w.handleSearch)
	page("GET /me", w.handleMe)
	page("POST /me/purge", w.handleMyPurge)
	page("POST /me/preferences", w.handlePreferences)
	page("POST /me/workstations/{id}/revoke", w.handleRevoke)
	page("GET /admin", w.handleAdmin)
	page("POST /admin/purge", w.handleAdminPurge)
	pages.HandleFunc("/", func(rw http.ResponseWriter, r *http.Request) {
		// A signed-in visitor gets the header and a way back.
		v, _ := w.viewer(r)
		w.message(rw, r, v, http.StatusNotFound, "Not found", "There is no such page.")
	})

	// Browsers send Sec-Fetch-Site or Origin; cross-origin form posts are
	// refused before any handler runs, in addition to the CSRF token.
	ui := securityHeaders(http.NewCrossOriginProtection().Handler(pages))
	root := http.NewServeMux()
	root.Handle("/api/", apiHandler)
	root.Handle("/healthz", apiHandler)
	root.Handle("/readyz", apiHandler)
	root.Handle("/", ui)
	return root
}

// cacheStatic lets browsers keep the files whose names carry their
// version (htmx and the fonts) for good, and the others for an hour.
func cacheStatic(h http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		font := strings.HasPrefix(r.URL.Path, "fonts/") && strings.HasSuffix(r.URL.Path, ".woff2")
		if font {
			// not in Go's built-in types, and system tables differ
			rw.Header().Set("Content-Type", "font/woff2")
		}
		if font || strings.HasPrefix(r.URL.Path, "htmx-") {
			rw.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			rw.Header().Set("Cache-Control", "public, max-age=3600")
		}
		h.ServeHTTP(rw, r)
	})
}

// securityHeaders forbids inline scripts and styles, other origins'
// fonts, framing and cross-origin form targets, and keeps personal pages
// out of caches.
func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		hd := rw.Header()
		hd.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; font-src 'self'; "+
			"connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "same-origin")
		hd.Set("X-Frame-Options", "DENY")
		if !strings.HasPrefix(r.URL.Path, "/static/") {
			hd.Set("Cache-Control", "no-store")
		}
		h.ServeHTTP(rw, r)
	})
}

func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails, see crypto/rand
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashToken(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

func isHTMX(r *http.Request) bool { return r.Header.Get("HX-Request") == "true" }

// signedIn resolves the web session, applies the web group and checks the
// CSRF token of every state-changing request.
func (w *Web) signedIn(h pageHandler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		v, err := w.viewer(r)
		if errors.Is(err, store.ErrNotFound) {
			w.toLogin(rw, r)
			return
		}
		if err != nil {
			w.cfg.Log.Error("web session lookup failed", "err", err)
			w.message(rw, r, nil, http.StatusInternalServerError, "Something went wrong", "Please try again.")
			return
		}
		if w.cfg.Group != "" && !v.ID.Subject().InGroup(w.cfg.Group) {
			w.message(rw, r, v, http.StatusForbidden, "No access",
				"Your account is not in the group that may use this web UI.")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			r.Body = http.MaxBytesReader(rw, r.Body, maxForm)
			token := r.Header.Get("X-CSRF-Token")
			if token == "" {
				token = r.PostFormValue("csrf")
			}
			if subtle.ConstantTimeCompare([]byte(token), []byte(v.CSRF)) != 1 {
				w.message(rw, r, v, http.StatusForbidden, "Request refused",
					"The form was stale or did not come from this site. Reload the page and try again.")
				return
			}
		}
		h(rw, r, v)
	})
}

// viewer returns the signed-in person, or store.ErrNotFound.
func (w *Web) viewer(r *http.Request) (*viewer, error) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return nil, store.ErrNotFound
	}
	idHash := hashToken(c.Value)
	ws, err := w.cfg.Store.WebSessionByID(r.Context(), idHash)
	if err != nil {
		return nil, err
	}
	id := auth.Identity{
		Person: ws.Person, DisplayName: ws.DisplayName,
		Groups: w.cfg.Freshness.Groups(ws.Groups, ws.GroupsRefreshedAt, time.Now()),
	}
	return &viewer{ID: id, CSRF: ws.CSRFToken, Admin: id.Subject().InGroup(w.cfg.AdminsGroup), idHash: idHash}, nil
}

// toLogin sends a visitor without a session to the sign-in.
//
// A form sent after the sign-in expired cannot follow a redirect to the
// identity provider: the page's form-action allows only this site, so the
// browser would silently drop the navigation and the text with it. Such a
// request gets a page of this site instead that says nothing was sent,
// shows the text and leads to the sign-in and back. Requests of the page's
// own scripts get a bare 401, which the page turns into a notice.
func (w *Web) toLogin(rw http.ResponseWriter, r *http.Request) {
	if isHTMX(r) || r.Header.Get("Accept") == "text/event-stream" {
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		r.Body = http.MaxBytesReader(rw, r.Body, maxForm)
		back := safeReturn(r.PostFormValue("return"), sameOriginPath(r, "/"))
		w.render(rw, r, http.StatusUnauthorized, "message", "Sign-in expired", "", nil, messagePage{
			Heading: "Your sign-in expired",
			Text:    "Nothing was sent. Sign in again, then send it once more: this browser puts your text back into the form.",
			Draft:   r.PostFormValue("body"), Back: loginLink(back), BackText: "Sign in again",
		})
		return
	}
	http.Redirect(rw, r, loginLink(r.URL.RequestURI()), http.StatusSeeOther)
}

// loginLink starts a sign-in that comes back to path.
func loginLink(path string) string {
	return "/auth/login?return=" + url.QueryEscape(path)
}

// sameOriginPath returns the path of the page a request came from when that
// page is on this site, else fallback.
func sameOriginPath(r *http.Request, fallback string) string {
	ref, err := url.Parse(r.Referer())
	if err != nil || ref.Host != r.Host {
		return fallback
	}
	return safeReturn(ref.RequestURI(), fallback)
}

// safeReturn accepts only a path on this site as a place to go back to.
func safeReturn(s, fallback string) string {
	if !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || strings.HasPrefix(s, "/\\") {
		return fallback
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return fallback
	}
	return s
}

// page is what every template gets.
type page struct {
	Title string
	Nav   string
	V     *viewer
	HTMX  string
	// Search fills the header's search field.
	Search searchBox
	// LiveThread is the thread and LiveScope the scope whose messages the
	// page follows, if any.
	LiveThread, LiveScope string
	Data                  any
}

// searchBox is the header's search field: the query shown, and the
// repository it may keep to on a page about one.
type searchBox struct {
	Q    string
	Repo string
}

// searchIn is the search field of a page about a scope.
func searchIn(s *api.Scope) searchBox {
	if s == nil {
		return searchBox{}
	}
	return searchBox{Repo: s.Repo}
}

// render writes a page with status.
func (w *Web) render(rw http.ResponseWriter, r *http.Request, status int, name, title, nav string, v *viewer, data any) {
	w.renderPage(rw, r, status, name, page{Title: title, Nav: nav, V: v, Data: data})
}

// renderPage writes a page whose header needs more than a title.
func (w *Web) renderPage(rw http.ResponseWriter, r *http.Request, status int, name string, p page) {
	p.HTMX = HTMXVersion
	w.execute(rw, r, status, name, "layout.html", p)
}

// execute renders a template of a page set into a buffer first, so a
// failing template never sends half a page.
func (w *Web) execute(rw http.ResponseWriter, r *http.Request, status int, set, tmpl string, data any) {
	var buf bytes.Buffer
	if err := w.pages[set].ExecuteTemplate(&buf, tmpl, data); err != nil {
		w.cfg.Log.Error("template failed", "template", set, "path", r.URL.Path, "err", err)
		http.Error(rw, "internal error", http.StatusInternalServerError)
		return
	}
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.WriteHeader(status)
	_, _ = buf.WriteTo(rw)
}

type messagePage struct {
	Heading string
	Text    string
	// Back and BackText name the way on; without them a signed-in viewer
	// gets a link to Now.
	Back, BackText string
	// Draft is text a form sent that was not posted, shown to copy.
	Draft string
}

// message renders a short page with a heading and a text.
func (w *Web) message(rw http.ResponseWriter, r *http.Request, v *viewer, status int, heading, text string) {
	w.render(rw, r, status, "message", heading, "", v, messagePage{Heading: heading, Text: text})
}

// apiError is a non-2xx answer of the API.
type apiError struct {
	Status int
	Body   api.Error
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%d %s: %s", e.Status, e.Body.Code, e.Body.Message)
}

// statusOf returns the HTTP status of an API error, or 0.
func statusOf(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 0
}

// recorder captures an in-process API response.
type recorder struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (r *recorder) Header() http.Header { return r.header }
func (r *recorder) WriteHeader(code int) {
	if r.code == 0 {
		r.code = code
	}
}
func (r *recorder) Write(b []byte) (int, error) {
	if r.code == 0 {
		r.code = http.StatusOK
	}
	return r.body.Write(b)
}

// api returns a client of the API acting as the viewer.
func (w *Web) api(v *viewer) apiClient { return apiClient{h: w.cfg.API, id: v.ID} }

// apiClient calls the API handler in process as one person.
type apiClient struct {
	h  http.Handler
	id auth.Identity
}

// do sends a request and decodes a 2xx JSON answer into out (if not nil).
// Non-2xx answers return an *apiError.
func (c apiClient) do(ctx context.Context, method, path string, query url.Values, body, out any, header ...string) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(auth.WithIdentity(ctx, c.id), method, path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := &recorder{header: http.Header{}}
	c.h.ServeHTTP(rec, req)
	if rec.code == 0 {
		rec.code = http.StatusOK
	}
	if rec.code >= 300 {
		e := &apiError{Status: rec.code}
		_ = json.Unmarshal(rec.body.Bytes(), &e.Body)
		return e
	}
	if out != nil && rec.body.Len() > 0 {
		return json.Unmarshal(rec.body.Bytes(), out)
	}
	return nil
}

// fail renders an API error as a page.
func (w *Web) fail(rw http.ResponseWriter, r *http.Request, v *viewer, err error) {
	var ae *apiError
	if !errors.As(err, &ae) {
		if r.Context().Err() == nil {
			w.cfg.Log.Error("web request failed", "path", r.URL.Path, "err", err)
		}
		w.message(rw, r, v, http.StatusInternalServerError, "Something went wrong", "Please try again.")
		return
	}
	switch ae.Status {
	case http.StatusNotFound, http.StatusForbidden:
		// Both look the same, so pages do not reveal what exists.
		w.message(rw, r, v, http.StatusNotFound, "Not found", "It does not exist, or you may not read it.")
	case http.StatusBadRequest, http.StatusConflict, http.StatusTooManyRequests:
		w.message(rw, r, v, ae.Status, "Not possible", ae.Body.Message)
	case http.StatusNotImplemented:
		w.message(rw, r, v, ae.Status, "Not available", "This server does not offer this yet.")
	default:
		w.cfg.Log.Error("web API call failed", "path", r.URL.Path, "err", err)
		w.message(rw, r, v, http.StatusInternalServerError, "Something went wrong", "Please try again.")
	}
}
