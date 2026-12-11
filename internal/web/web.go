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
var pageNames = []string{"rooms", "room", "thread", "sessions", "session", "search", "me", "admin", "message"}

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

var funcs = template.FuncMap{
	"when": func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") },
	"iso":  func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
	"date": func(t time.Time) string { return t.UTC().Format("2006-01-02") },
	"short": func(id string) string {
		if len(id) > 8 {
			return id[:8]
		}
		return id
	},
	"glyph":    func(k api.MessageKind) string { return kindGlyphs[k] },
	"marks":    marks,
	"markdown": markdown,
	"counts":   counts,
	"duration": duration,
	"preview":  preview,
	"rest":     rest,
	"lines":    lines,
	"add":      func(a, b int) int { return a + b },
	"msgctx":   func(m messageView, csrf, ret string) msgCtx { return msgCtx{messageView: m, CSRF: csrf, Return: ret} },
	"postctx": func(room, csrf, key, thread string) postCtx {
		return postCtx{Room: room, CSRF: csrf, Key: key, Thread: thread}
	},
}

// kindGlyphs mark message kinds as the status line and the pane do.
var kindGlyphs = map[api.MessageKind]string{
	api.KindQuestion: "?", api.KindAnswer: "=", api.KindWarning: "!", api.KindNote: "·",
}

// msgCtx is what the message partial needs.
type msgCtx struct {
	messageView
	CSRF   string
	Return string
}

// postCtx is what the post form partial needs.
type postCtx struct {
	Room, CSRF, Key, Thread string
}

// viewer is the signed-in person of a request.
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

	page("GET /{$}", func(rw http.ResponseWriter, r *http.Request, _ *viewer) {
		http.Redirect(rw, r, "/rooms", http.StatusSeeOther)
	})
	page("GET /rooms", w.handleRooms)
	page("GET /rooms/{id}", w.handleRoom)
	page("GET /rooms/{id}/presence", w.handlePresence)
	page("GET /rooms/{id}/threads/{msg}", w.handleThread)
	page("POST /rooms/{id}/messages", w.handlePost)
	page("POST /messages/{id}/delete", w.handleDeleteMessage)
	page("GET /sessions", w.handleSessions)
	page("GET /sessions/{id}", w.handleSession)
	page("POST /sessions/{id}/turns/{seq}/release", w.sessionAction("POST", "/turns/{seq}/release", nil))
	page("POST /sessions/{id}/turns/{seq}/delete", w.sessionAction("DELETE", "/turns/{seq}", nil))
	page("POST /sessions/{id}/transcript/delete", w.sessionAction("DELETE", "/transcript", nil))
	page("POST /sessions/{id}/pin", w.sessionAction("PUT", "/pin", pinBody))
	page("POST /sessions/{id}/unpin", w.sessionAction("DELETE", "/pin", nil))
	page("POST /sessions/{id}/purge", w.handlePurgeSession)
	page("GET /search", w.handleSearch)
	page("GET /me", w.handleMe)
	page("POST /me/purge", w.handleMyPurge)
	page("POST /me/workstations/{id}/revoke", w.handleRevoke)
	page("GET /admin", w.handleAdmin)
	page("POST /admin/purge", w.handleAdminPurge)
	pages.HandleFunc("/", func(rw http.ResponseWriter, r *http.Request) {
		w.message(rw, r, nil, http.StatusNotFound, "Not found", "There is no such page.")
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
func (w *Web) toLogin(rw http.ResponseWriter, r *http.Request) {
	target := "/auth/login?return=" + url.QueryEscape(r.URL.RequestURI())
	if r.Method != http.MethodGet || isHTMX(r) {
		target = "/auth/login"
	}
	if isHTMX(r) {
		rw.Header().Set("HX-Redirect", target)
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	http.Redirect(rw, r, target, http.StatusSeeOther)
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
	Data  any
}

// render writes a page with status.
func (w *Web) render(rw http.ResponseWriter, r *http.Request, status int, name, title, nav string, v *viewer, data any) {
	w.execute(rw, r, status, name, "layout.html", page{Title: title, Nav: nav, V: v, HTMX: HTMXVersion, Data: data})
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
	Back    string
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
