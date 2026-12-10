package server

import (
	"errors"
	"flag"
	"net/url"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
)

// WebConfig configures the web UI's sign-in and the refresh of people's
// groups from the identity provider.
type WebConfig struct {
	// ClientID is the web UI's OIDC client; empty turns the web UI off.
	ClientID string
	// ClientSecret is empty for a public client (PKCE only).
	ClientSecret string
	RedirectURL  string
	Scopes       string
	// Group may use the web UI; empty lets every signed-in person in.
	Group      string
	SessionTTL time.Duration

	// TokenKey is the base64 AES-256 key that seals stored refresh tokens
	// and the sign-in state cookie.
	TokenKey string
	// GroupsRefreshInterval is how often groups are refreshed with stored
	// refresh tokens; zero turns refreshing (and expiry of groups) off.
	GroupsRefreshInterval time.Duration
	// GroupsGrace is how long groups still count after a refresh is due
	// and failing.
	GroupsGrace time.Duration
}

// Enabled reports whether the web UI is configured.
func (w WebConfig) Enabled() bool { return w.ClientID != "" }

// ScopeList returns the web client's scopes.
func (w WebConfig) ScopeList() []string { return strings.Fields(w.Scopes) }

// Freshness is how long stored groups count.
func (c *Config) Freshness() auth.Freshness {
	if c.Web.GroupsRefreshInterval <= 0 {
		return auth.Freshness{}
	}
	return auth.Freshness{MaxAge: c.Web.GroupsRefreshInterval + c.Web.GroupsGrace}
}

// refreshesGroups reports whether stored groups are refreshed from the
// identity provider, which needs refresh tokens and so the token key.
func (c *Config) refreshesGroups() bool {
	return c.OIDCIssuer != "" && c.Web.GroupsRefreshInterval > 0
}

// isLoopback reports whether a host is this machine, where browsers treat
// plain HTTP as secure enough for Secure cookies.
func isLoopback(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func registerWebFlags(fs *flag.FlagSet, w *WebConfig) {
	fs.StringVar(&w.ClientID, "web-oidc-client-id", "", "OIDC client of the web UI; empty turns the web UI off")
	fs.StringVar(&w.ClientSecret, "web-oidc-client-secret", "", "secret of the web UI's client; empty for a public client (prefer the environment variable)")
	fs.StringVar(&w.RedirectURL, "web-oidc-redirect-url", "", "the web UI's callback, https://<host>/auth/callback")
	fs.StringVar(&w.Scopes, "web-oidc-scopes", "openid profile", "space-separated scopes of the web sign-in; add offline_access for refresh tokens")
	fs.StringVar(&w.Group, "web-group", "", "group that may use the web UI; empty admits every signed-in person")
	w.SessionTTL = 12 * time.Hour
	fs.Var(days{&w.SessionTTL}, "web-session-ttl", "how long a web sign-in lasts")
	fs.StringVar(&w.TokenKey, "token-encryption-key", "", "base64 AES-256 key that seals stored refresh tokens (prefer the environment variable)")
	w.GroupsRefreshInterval = time.Hour
	w.GroupsGrace = 24 * time.Hour
	fs.Var(days{&w.GroupsRefreshInterval}, "groups-refresh-interval", "how often people's groups are refreshed with their refresh tokens; 0 keeps groups from sign-in forever")
	fs.Var(days{&w.GroupsGrace}, "groups-grace", "how long groups still count after refreshing them is due and fails")
}

func (c *Config) validateWeb() []error {
	var errs []error
	w := c.Web
	if (w.Enabled() || c.refreshesGroups()) && w.TokenKey == "" {
		errs = append(errs, errors.New("--token-encryption-key is required with the web UI or with --groups-refresh-interval"))
	}
	if w.TokenKey != "" {
		if _, err := auth.ParseSealerKey(w.TokenKey); err != nil {
			errs = append(errs, errors.New("--token-encryption-key: "+err.Error()))
		}
	}
	if w.GroupsRefreshInterval < 0 || w.GroupsGrace < 0 {
		errs = append(errs, errors.New("--groups-refresh-interval and --groups-grace must not be negative"))
	}
	if !w.Enabled() {
		return errs
	}
	if c.OIDCIssuer == "" {
		errs = append(errs, errors.New("--oidc-issuer is required with --web-oidc-client-id"))
	}
	if u, err := url.Parse(w.RedirectURL); err != nil || u.Host == "" || u.Path != "/auth/callback" ||
		(u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname()))) {
		errs = append(errs, errors.New("--web-oidc-redirect-url must be https://<host>/auth/callback (http only for localhost)"))
	}
	if w.SessionTTL <= 0 {
		errs = append(errs, errors.New("--web-session-ttl must be positive"))
	}
	return errs
}
