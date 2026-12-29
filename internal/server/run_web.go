package server

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/web"
)

// identityClients sets up the sealer and the OIDC clients that refresh
// groups, and returns the web UI's client (nil when the web UI is off).
func (c *Config) identityClients(d *Deps) (*auth.Client, error) {
	if c.Web.TokenKey != "" {
		key, err := auth.ParseSealerKey(c.Web.TokenKey)
		if err != nil {
			return nil, err
		}
		if d.Sealer, err = auth.NewSealer(key); err != nil {
			return nil, err
		}
	}
	claims := auth.ClaimNames{Person: c.OIDCPersonClaim, Groups: c.OIDCGroupsClaim, Name: c.OIDCNameClaim}
	if c.OIDCIssuer != "" && c.OIDCClientID != "" {
		// Helpers sign in with this public client, so their refresh tokens
		// belong to it.
		d.WorkstationTokens = auth.NewClient(auth.ClientConfig{Issuer: c.OIDCIssuer, ClientID: c.OIDCClientID, Claims: claims})
	}
	if !c.Web.Enabled() {
		return nil, nil
	}
	client := auth.NewClient(auth.ClientConfig{
		Issuer: c.OIDCIssuer, ClientID: c.Web.ClientID, ClientSecret: c.Web.ClientSecret,
		RedirectURL: c.Web.RedirectURL, Scopes: c.Web.ScopeList(), Claims: claims,
	})
	d.WebTokens = client
	return client, nil
}

// withWeb returns the API handler, with the web UI in front of it when the
// web UI is configured.
func (s *Server) withWeb(client *auth.Client) (http.Handler, error) {
	apiHandler := s.Handler()
	if client == nil {
		return apiHandler, nil
	}
	ui, err := web.New(web.Config{
		Client: client, Sealer: s.Sealer, Store: s.Store, API: apiHandler, Signals: s.Fanout,
		SessionTTL: s.cfg.Web.SessionTTL, Freshness: s.cfg.Freshness(),
		Group: s.cfg.Web.Group, AdminsGroup: s.cfg.AdminsGroup,
		Retention: s.cfg.retentionOverview(), Log: s.Log,
	})
	if err != nil {
		return nil, err
	}
	return ui.Handler(), nil
}

// retentionOverview lists the retention periods for the admin page.
func (c *Config) retentionOverview() []web.Retention {
	return []web.Retention{
		{Item: "Messages about repositories and general messages", Kept: humanDuration(c.RepoRetention)},
		{Item: "Messages about tickets", Kept: humanDuration(c.TaskRetention) + " after the ticket's conversation closes; it closes after " +
			humanDuration(c.TaskIdleClose) + " without a post or when the ticket is done"},
		{Item: "Direct messages", Kept: humanDuration(c.DirectRetention)},
		{Item: "Tombstones of deleted items", Kept: humanDuration(c.TombstoneRetention)},
		{Item: "Web sign-ins", Kept: humanDuration(c.Web.SessionTTL)},
	}
}

// humanDuration writes whole days as days and anything else as a Go
// duration.
func humanDuration(d time.Duration) string {
	if d > 0 && d%(24*time.Hour) == 0 {
		n := int(d / (24 * time.Hour))
		if n == 1 {
			return "1 day"
		}
		return strconv.Itoa(n) + " days"
	}
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
