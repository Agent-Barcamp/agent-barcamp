package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// ClientConfig configures an OIDC client: the web UI's client for sign-in,
// or the helpers' public client whose refresh tokens the server holds.
type ClientConfig struct {
	Issuer   string
	ClientID string
	// ClientSecret is empty for a public client, which relies on PKCE alone.
	ClientSecret string
	// RedirectURL is where the provider sends the browser back; only
	// needed for sign-in.
	RedirectURL string
	Scopes      []string
	Claims      ClaimNames
	// HTTPClient talks to the provider; nil uses a client with a timeout.
	HTTPClient *http.Client
}

// Tokens are what a sign-in returns besides the claims.
type Tokens struct {
	// RefreshToken is empty unless the provider issued one (typically only
	// with the offline_access scope).
	RefreshToken string
}

// Refresher exchanges a refresh token for the person's current claims and
// the refresh token to use next time (the same one unless the provider
// rotates it).
type Refresher interface {
	Refresh(ctx context.Context, refreshToken string) (Claims, string, error)
}

// Client signs people in with the authorization code flow and PKCE, and
// refreshes their claims with refresh tokens. Discovery happens on first
// use, so the server starts while the provider is unreachable.
type Client struct {
	cfg ClientConfig

	mu       sync.Mutex
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
}

// NewClient returns an OIDC client.
func NewClient(cfg ClientConfig) *Client {
	cfg.Claims = cfg.Claims.withDefaults()
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &Client{cfg: cfg}
}

// ctx carries the HTTP client to go-oidc and oauth2.
func (c *Client) ctx(ctx context.Context) context.Context {
	return oidc.ClientContext(context.WithValue(ctx, oauth2.HTTPClient, c.cfg.HTTPClient), c.cfg.HTTPClient)
}

func (c *Client) discover(ctx context.Context) (*oidc.Provider, *oidc.IDTokenVerifier, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.provider != nil {
		return c.provider, c.verifier, nil
	}
	// The provider keeps using this context to fetch keys later.
	p, err := oidc.NewProvider(c.ctx(context.WithoutCancel(ctx)), c.cfg.Issuer)
	if err != nil {
		return nil, nil, fmt.Errorf("oidc discovery: %w", err)
	}
	c.provider, c.verifier = p, p.Verifier(&oidc.Config{ClientID: c.cfg.ClientID})
	return c.provider, c.verifier, nil
}

func (c *Client) oauth2(p *oidc.Provider) *oauth2.Config {
	ep := p.Endpoint()
	if c.cfg.ClientSecret == "" {
		// Public clients send their id in the form, never basic auth.
		ep.AuthStyle = oauth2.AuthStyleInParams
	}
	return &oauth2.Config{
		ClientID: c.cfg.ClientID, ClientSecret: c.cfg.ClientSecret,
		Endpoint: ep, RedirectURL: c.cfg.RedirectURL, Scopes: c.cfg.Scopes,
	}
}

// AuthCodeURL returns the provider's sign-in URL for a state, a PKCE
// verifier (from oauth2.GenerateVerifier) and a nonce.
func (c *Client) AuthCodeURL(ctx context.Context, state, verifier, nonce string) (string, error) {
	p, _, err := c.discover(ctx)
	if err != nil {
		return "", err
	}
	return c.oauth2(p).AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oidc.Nonce(nonce)), nil
}

// Exchange redeems an authorization code and returns the signed-in person
// from the ID token, which must carry the nonce.
func (c *Client) Exchange(ctx context.Context, code, verifier, nonce string) (Claims, Tokens, error) {
	p, v, err := c.discover(ctx)
	if err != nil {
		return Claims{}, Tokens{}, err
	}
	tok, err := c.oauth2(p).Exchange(c.ctx(ctx), code, oauth2.VerifierOption(verifier))
	if err != nil {
		return Claims{}, Tokens{}, fmt.Errorf("%w: code exchange: %v", ErrUnauthenticated, err)
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return Claims{}, Tokens{}, fmt.Errorf("%w: no ID token", ErrUnauthenticated)
	}
	idt, err := v.Verify(c.ctx(ctx), raw)
	if err != nil {
		return Claims{}, Tokens{}, fmt.Errorf("%w: %v", ErrUnauthenticated, err)
	}
	if idt.Nonce != nonce {
		return Claims{}, Tokens{}, fmt.Errorf("%w: nonce mismatch", ErrUnauthenticated)
	}
	var claims map[string]any
	if err := idt.Claims(&claims); err != nil {
		return Claims{}, Tokens{}, fmt.Errorf("%w: %v", ErrUnauthenticated, err)
	}
	cl, err := c.cfg.Claims.claims(claims)
	return cl, Tokens{RefreshToken: tok.RefreshToken}, err
}

// ErrRefresh means the provider refused a refresh token or its answer was
// unusable. Callers fall back to the claims they stored.
var ErrRefresh = errors.New("refresh failed")

// Refresh implements Refresher. It reads the claims from the ID token of
// the refresh response or, if the provider sends none, from the userinfo
// endpoint.
func (c *Client) Refresh(ctx context.Context, refreshToken string) (Claims, string, error) {
	p, v, err := c.discover(ctx)
	if err != nil {
		return Claims{}, "", err
	}
	tok, err := c.oauth2(p).TokenSource(c.ctx(ctx), &oauth2.Token{RefreshToken: refreshToken}).Token()
	if err != nil {
		return Claims{}, "", fmt.Errorf("%w: %v", ErrRefresh, err)
	}
	var raw map[string]any
	if idToken, _ := tok.Extra("id_token").(string); idToken != "" {
		idt, err := v.Verify(c.ctx(ctx), idToken)
		if err != nil {
			return Claims{}, "", fmt.Errorf("%w: ID token: %v", ErrRefresh, err)
		}
		if err := idt.Claims(&raw); err != nil {
			return Claims{}, "", fmt.Errorf("%w: %v", ErrRefresh, err)
		}
	} else {
		info, err := p.UserInfo(c.ctx(ctx), oauth2.StaticTokenSource(tok))
		if err != nil {
			return Claims{}, "", fmt.Errorf("%w: userinfo: %v", ErrRefresh, err)
		}
		if err := info.Claims(&raw); err != nil {
			return Claims{}, "", fmt.Errorf("%w: %v", ErrRefresh, err)
		}
	}
	cl, err := c.cfg.Claims.claims(raw)
	if err != nil {
		return Claims{}, "", fmt.Errorf("%w: %v", ErrRefresh, err)
	}
	next := tok.RefreshToken
	if next == "" {
		next = refreshToken
	}
	return cl, next, nil
}
