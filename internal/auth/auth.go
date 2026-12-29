// Package auth checks the credentials callers present to the server:
// workstation credentials, OIDC access tokens at enrolment, development
// tokens, and projected service-account tokens of in-cluster agents.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/Agent-Barcamp/agent-barcamp/internal/providers"
)

// ErrUnauthenticated means the credential is missing, malformed or invalid.
var ErrUnauthenticated = errors.New("unauthenticated")

// Identity is an authenticated caller.
type Identity struct {
	Person      string
	DisplayName string
	Groups      []string
	// WorkstationID is set when the caller presented a workstation
	// credential (or a development token, which maps to a workstation).
	// For an in-cluster agent it is its service's workstation.
	WorkstationID string
	// Service is set for an in-cluster agent; Person is then its team,
	// TeamPrefix + team.
	Service *Service
}

// Subject returns the identity as providers see it.
func (i Identity) Subject() providers.Subject {
	return providers.Subject{Person: i.Person, Groups: i.Groups}
}

// Owns reports whether the caller owns items of an owner: their own, or,
// for a person in the team's group, what the team's in-cluster agents wrote
// (owner TeamPrefix + team).
func (i Identity) Owns(owner string) bool {
	return slices.Contains(i.Owners(), owner)
}

// Owners lists the owners whose items the caller owns, as Owns decides:
// the caller and, for a person, the teams of their groups.
func (i Identity) Owners() []string {
	out := []string{i.Person}
	if i.Service == nil {
		for _, g := range i.Groups {
			if g != "" {
				out = append(out, TeamPrefix+g)
			}
		}
	}
	return out
}

// NewCredential returns a new workstation credential (32 random bytes,
// base64url-encoded) and its SHA-256, which is all the server stores.
func NewCredential() (string, []byte) {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails, see crypto/rand
	c := base64.RawURLEncoding.EncodeToString(b)
	return c, HashCredential(c)
}

// HashCredential returns the SHA-256 of a credential.
func HashCredential(c string) []byte {
	h := sha256.Sum256([]byte(c))
	return h[:]
}

// BearerToken returns the token of an "Authorization: Bearer" header.
func BearerToken(header string) (string, bool) {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return "", false
	}
	return strings.TrimSpace(token), true
}

// DevPrefix starts a development token.
const DevPrefix = "dev:"

// ParseDevToken parses "dev:<person>" or "dev:<person>:<group>,<group>".
func ParseDevToken(token string) (Claims, bool) {
	rest, ok := strings.CutPrefix(token, DevPrefix)
	if !ok {
		return Claims{}, false
	}
	person, groups, _ := strings.Cut(rest, ":")
	if person == "" {
		return Claims{}, false
	}
	c := Claims{Person: person, DisplayName: person}
	for g := range strings.SplitSeq(groups, ",") {
		if g != "" {
			c.Groups = append(c.Groups, g)
		}
	}
	return c, true
}

// LooksLikeJWT reports whether a token has the three parts of a JWT.
// Workstation credentials never contain dots.
func LooksLikeJWT(token string) bool {
	return strings.Count(token, ".") == 2
}

// Claims is what a verified token says about a person.
type Claims struct {
	Person      string
	DisplayName string
	Groups      []string
}

// TokenVerifier checks a bearer token and returns the claims it carries.
type TokenVerifier interface {
	Verify(ctx context.Context, token string) (Claims, error)
}

// OIDCConfig configures access-token verification against an OIDC issuer.
type OIDCConfig struct {
	Issuer string
	// Audience must appear in the token's aud claim; empty skips the check.
	Audience string
	// PersonClaim names the claim that identifies the person; default "sub".
	PersonClaim string
	// GroupsClaim names the claim that lists the person's groups; default
	// "groups".
	GroupsClaim string
	// NameClaim names the claim with a display name; default "name".
	NameClaim string
}

// OIDC verifies JWT access tokens with the issuer's published keys
// (discovery and JWKS, refreshed by go-oidc). Discovery happens on first use,
// so the server starts while the issuer is unreachable.
type OIDC struct {
	cfg      OIDCConfig
	mu       sync.Mutex
	verifier *oidc.IDTokenVerifier
}

// NewOIDC returns an OIDC access-token verifier.
func NewOIDC(cfg OIDCConfig) *OIDC {
	return &OIDC{cfg: cfg}
}

func (c OIDCConfig) claimNames() ClaimNames {
	return ClaimNames{Person: c.PersonClaim, Groups: c.GroupsClaim, Name: c.NameClaim}.withDefaults()
}

func (o *OIDC) getVerifier(ctx context.Context) (*oidc.IDTokenVerifier, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.verifier != nil {
		return o.verifier, nil
	}
	// The provider keeps using this context to fetch keys later.
	p, err := oidc.NewProvider(context.WithoutCancel(ctx), o.cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("oidc discovery: %w", err)
	}
	o.verifier = p.Verifier(&oidc.Config{ClientID: o.cfg.Audience, SkipClientIDCheck: o.cfg.Audience == ""})
	return o.verifier, nil
}

// Verify implements TokenVerifier.
func (o *OIDC) Verify(ctx context.Context, token string) (Claims, error) {
	v, err := o.getVerifier(ctx)
	if err != nil {
		return Claims{}, err
	}
	tok, err := v.Verify(ctx, token)
	if err != nil {
		return Claims{}, fmt.Errorf("%w: %v", ErrUnauthenticated, err)
	}
	var raw map[string]any
	if err := tok.Claims(&raw); err != nil {
		return Claims{}, fmt.Errorf("%w: %v", ErrUnauthenticated, err)
	}
	return o.cfg.claimNames().claims(raw)
}

// ClaimNames name the claims that carry a person's identity.
type ClaimNames struct {
	// Person identifies the person; default "sub".
	Person string
	// Groups lists the person's groups; default "groups".
	Groups string
	// Name carries a display name; default "name".
	Name string
}

func (n ClaimNames) withDefaults() ClaimNames {
	if n.Person == "" {
		n.Person = "sub"
	}
	if n.Groups == "" {
		n.Groups = "groups"
	}
	if n.Name == "" {
		n.Name = "name"
	}
	return n
}

// claims reads a person's identity from token or userinfo claims. Leading
// slashes of group paths (as some providers send them) are dropped.
func (n ClaimNames) claims(raw map[string]any) (Claims, error) {
	person, _ := raw[n.Person].(string)
	if person == "" {
		return Claims{}, fmt.Errorf("%w: claim %q missing", ErrUnauthenticated, n.Person)
	}
	c := Claims{Person: person, DisplayName: person}
	if name, _ := raw[n.Name].(string); name != "" {
		c.DisplayName = name
	}
	switch g := raw[n.Groups].(type) {
	case string:
		c.Groups = []string{strings.TrimPrefix(g, "/")}
	case []any:
		for _, v := range g {
			if s, ok := v.(string); ok {
				c.Groups = append(c.Groups, strings.TrimPrefix(s, "/"))
			}
		}
	}
	return c, nil
}

// ServiceAccountReviewer checks a projected Kubernetes service-account token
// (with TokenReview) and maps it to a configured service. The in-cluster A2A
// connector authenticates this way.
type ServiceAccountReviewer interface {
	Review(ctx context.Context, token string) (Identity, error)
	// Service returns the configured service of a name.
	Service(name string) (Service, bool)
}

// NoServiceAccounts refuses every service-account token. It stands in when
// no in-cluster agents are configured.
type NoServiceAccounts struct{}

// Review implements ServiceAccountReviewer.
func (NoServiceAccounts) Review(context.Context, string) (Identity, error) {
	return Identity{}, fmt.Errorf("%w: in-cluster agents are not configured", ErrUnauthenticated)
}

// Service implements ServiceAccountReviewer.
func (NoServiceAccounts) Service(string) (Service, bool) { return Service{}, false }
