// Package oidctest is a fake OIDC provider for tests: discovery, JWKS, an
// authorization endpoint that signs in a chosen person at once, a token
// endpoint with PKCE, client authentication, refresh-token rotation, and a
// userinfo endpoint.
package oidctest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// User is what the provider knows about a person.
type User struct {
	Name   string
	Groups []string
}

type client struct {
	secret string // empty for a public client
}

type grant struct {
	clientID, redirectURI, challenge, nonce, person string
	offline                                         bool
}

type refreshGrant struct {
	clientID, person string
}

// Provider is a running fake OIDC provider. Its setters are safe to call
// while servers under test talk to it.
type Provider struct {
	URL string

	t   testing.TB
	srv *httptest.Server
	key *rsa.PrivateKey

	mu       sync.Mutex
	clients  map[string]client
	users    map[string]User
	login    string
	codes    map[string]grant
	refresh  map[string]refreshGrant
	access   map[string]string // access token -> person
	failing  bool
	noIDTok  bool
	refreshN int
}

// New starts a provider and stops it when the test ends.
func New(t testing.TB) *Provider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &Provider{
		t: t, key: key,
		clients: map[string]client{}, users: map[string]User{},
		codes: map[string]grant{}, refresh: map[string]refreshGrant{}, access: map[string]string{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", p.discovery)
	mux.HandleFunc("GET /jwks", p.jwks)
	mux.HandleFunc("GET /authorize", p.authorize)
	mux.HandleFunc("POST /token", p.token)
	mux.HandleFunc("GET /userinfo", p.userinfo)
	p.srv = httptest.NewServer(mux)
	p.URL = p.srv.URL
	t.Cleanup(p.srv.Close)
	return p
}

// AddClient registers a client; an empty secret makes it public.
func (p *Provider) AddClient(id, secret string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clients[id] = client{secret: secret}
}

// SetUser sets a person's name and groups.
func (p *Provider) SetUser(person string, u User) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.users[person] = u
}

// SignInAs makes the authorization endpoint sign in this person.
func (p *Provider) SignInAs(person string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.login = person
}

// FailRefresh makes refresh-token grants fail (true) or work again.
func (p *Provider) FailRefresh(fail bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failing = fail
}

// OmitIDTokenOnRefresh makes refresh responses carry no ID token, so
// clients must ask the userinfo endpoint.
func (p *Provider) OmitIDTokenOnRefresh(omit bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.noIDTok = omit
}

// Refreshes counts successful refresh-token grants.
func (p *Provider) Refreshes() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.refreshN
}

// IssueRefreshToken returns a refresh token of a client for a person, as a
// helper holds after its own sign-in.
func (p *Provider) IssueRefreshToken(clientID, person string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	rt := random()
	p.refresh[rt] = refreshGrant{clientID: clientID, person: person}
	return rt
}

// Sign signs arbitrary claims with the provider's key.
func (p *Provider) Sign(claims map[string]any) string {
	b64 := base64.RawURLEncoding.EncodeToString
	header, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": "k1"})
	payload, _ := json.Marshal(claims)
	signing := b64(header) + "." + b64(payload)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, sum[:])
	if err != nil {
		p.t.Fatal(err)
	}
	return signing + "." + b64(sig)
}

func random() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (p *Provider) discovery(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                p.URL,
		"jwks_uri":                              p.URL + "/jwks",
		"authorization_endpoint":                p.URL + "/authorize",
		"token_endpoint":                        p.URL + "/token",
		"userinfo_endpoint":                     p.URL + "/userinfo",
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"code_challenge_methods_supported":      []string{"S256"},
	})
}

func (p *Provider) jwks(w http.ResponseWriter, _ *http.Request) {
	b64 := base64.RawURLEncoding.EncodeToString
	writeJSON(w, http.StatusOK, map[string]any{"keys": []map[string]any{{
		"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k1",
		"n": b64(p.key.N.Bytes()), "e": b64(big.NewInt(int64(p.key.E)).Bytes()),
	}}})
}

// authorize signs in the configured person without a prompt.
func (p *Provider) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.clients[q.Get("client_id")]; !ok {
		http.Error(w, "unknown client", http.StatusBadRequest)
		return
	}
	if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		http.Error(w, "code flow with S256 PKCE required", http.StatusBadRequest)
		return
	}
	if p.login == "" {
		http.Error(w, "nobody signs in", http.StatusForbidden)
		return
	}
	code := random()
	p.codes[code] = grant{
		clientID: q.Get("client_id"), redirectURI: q.Get("redirect_uri"), challenge: q.Get("code_challenge"),
		nonce: q.Get("nonce"), person: p.login, offline: slices.Contains(strings.Fields(q.Get("scope")), "offline_access"),
	}
	u, err := url.Parse(q.Get("redirect_uri"))
	if err != nil {
		http.Error(w, "bad redirect_uri", http.StatusBadRequest)
		return
	}
	v := u.Query()
	v.Set("code", code)
	v.Set("state", q.Get("state"))
	u.RawQuery = v.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func tokenError(w http.ResponseWriter, code string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": code})
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		tokenError(w, "invalid_request")
		return
	}
	id, secret, basic := r.BasicAuth()
	if !basic {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	} else {
		id, _ = url.QueryUnescape(id)
		secret, _ = url.QueryUnescape(secret)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.clients[id]
	if !ok || subtle.ConstantTimeCompare([]byte(c.secret), []byte(secret)) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		g, ok := p.codes[r.PostForm.Get("code")]
		delete(p.codes, r.PostForm.Get("code"))
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if !ok || g.clientID != id || g.redirectURI != r.PostForm.Get("redirect_uri") ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
			tokenError(w, "invalid_grant")
			return
		}
		rt := ""
		if g.offline {
			rt = random()
			p.refresh[rt] = refreshGrant{clientID: id, person: g.person}
		}
		p.issue(w, id, g.person, g.nonce, rt, true)
	case "refresh_token":
		old := r.PostForm.Get("refresh_token")
		g, ok := p.refresh[old]
		if !ok || g.clientID != id || p.failing {
			tokenError(w, "invalid_grant")
			return
		}
		delete(p.refresh, old)
		rt := random()
		p.refresh[rt] = g
		p.refreshN++
		p.issue(w, id, g.person, "", rt, !p.noIDTok)
	default:
		tokenError(w, "unsupported_grant_type")
	}
}

// issue answers a token request; p.mu is held.
func (p *Provider) issue(w http.ResponseWriter, clientID, person, nonce, refreshToken string, idToken bool) {
	now := time.Now()
	at := random()
	p.access[at] = person
	resp := map[string]any{"access_token": at, "token_type": "Bearer", "expires_in": 300}
	if refreshToken != "" {
		resp["refresh_token"] = refreshToken
	}
	if idToken {
		claims := p.claims(person)
		claims["iss"], claims["aud"] = p.URL, clientID
		claims["exp"], claims["iat"] = now.Add(5*time.Minute).Unix(), now.Unix()
		if nonce != "" {
			claims["nonce"] = nonce
		}
		resp["id_token"] = p.Sign(claims)
	}
	writeJSON(w, http.StatusOK, resp)
}

// claims returns a person's identity claims; p.mu is held.
func (p *Provider) claims(person string) map[string]any {
	u := p.users[person]
	groups := u.Groups
	if groups == nil {
		groups = []string{}
	}
	return map[string]any{"sub": person, "preferred_username": person, "name": u.Name, "groups": groups}
}

func (p *Provider) userinfo(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	p.mu.Lock()
	defer p.mu.Unlock()
	person, known := p.access[token]
	if !ok || !known {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	writeJSON(w, http.StatusOK, p.claims(person))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
