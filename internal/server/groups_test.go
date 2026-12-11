package server

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/oidctest"
)

func testSealer(t *testing.T) *auth.Sealer {
	t.Helper()
	s, err := auth.NewSealer(make([]byte, auth.SealerKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// A person's groups follow the identity provider: refreshed with the
// helper's refresh token, kept through a failing refresh for the grace
// period, and dropped after it.
func TestGroupsRefresh(t *testing.T) {
	p := oidctest.New(t)
	p.AddClient("cli", "")
	p.SetUser("dave", oidctest.User{Groups: []string{"acme-devs"}})
	r := newClusterWith(t, 1, func(c *Config) {
		c.Web.GroupsRefreshInterval = time.Hour
		c.Web.GroupsGrace = time.Hour
	}, func(d *Deps) {
		d.Sealer = testSealer(t)
		d.WorkstationTokens = auth.NewClient(auth.ClientConfig{Issuer: p.URL, ClientID: "cli"})
	})[0]
	ctx := context.Background()

	var enrolled api.EnrolWorkstationResponse
	r.client(t, "oidc:dave").must(http.StatusOK, "POST", "/api/v1/workstations",
		api.EnrolWorkstationRequest{Name: "laptop", RefreshToken: p.IssueRefreshToken("cli", "dave")}, &enrolled)
	dave := r.client(t, enrolled.Credential)
	dave.register("d1", "acme/api", "")

	readsRepoRoom := func() bool {
		t.Helper()
		var rooms []api.Room
		dave.must(http.StatusOK, "GET", "/api/v1/rooms", nil, &rooms)
		return slices.ContainsFunc(rooms, func(r api.Room) bool { return r.Key == "acme/api" })
	}
	setRefreshed := func(ago time.Duration) {
		t.Helper()
		if _, err := r.pool.Exec(ctx, `UPDATE workstations SET groups_refreshed_at = now() - $1::interval,
			refresh_attempted_at = NULL WHERE id = $2`, ago.String(), enrolled.WorkstationID); err != nil {
			t.Fatal(err)
		}
	}
	if !readsRepoRoom() {
		t.Fatal("enrolment groups do not count")
	}

	// Nothing is due within the interval.
	if err := r.srv.RefreshGroups(ctx); err != nil || p.Refreshes() != 0 {
		t.Fatalf("early refresh: %v, %d", err, p.Refreshes())
	}

	// Removed from the group: the next refresh takes the access away.
	p.SetUser("dave", oidctest.User{Groups: []string{}})
	setRefreshed(61 * time.Minute)
	if err := r.srv.RefreshGroups(ctx); err != nil {
		t.Fatal(err)
	}
	if p.Refreshes() != 1 || readsRepoRoom() {
		t.Fatalf("after removal: %d refreshes, still reads the room", p.Refreshes())
	}

	// Added back; the rotated refresh token was stored and works.
	p.SetUser("dave", oidctest.User{Groups: []string{"acme-devs"}})
	setRefreshed(61 * time.Minute)
	if err := r.srv.RefreshGroups(ctx); err != nil {
		t.Fatal(err)
	}
	if p.Refreshes() != 2 || !readsRepoRoom() {
		t.Fatalf("after re-adding: %d refreshes", p.Refreshes())
	}

	// The provider fails: stored groups count during the grace period...
	p.FailRefresh(true)
	setRefreshed(90 * time.Minute)
	if err := r.srv.RefreshGroups(ctx); err != nil {
		t.Fatal(err)
	}
	if !readsRepoRoom() {
		t.Fatal("groups dropped within the grace period")
	}
	// ...and no longer after it.
	if _, err := r.pool.Exec(ctx, `UPDATE workstations SET groups_refreshed_at = now() - interval '121 minutes'
		WHERE id = $1`, enrolled.WorkstationID); err != nil {
		t.Fatal(err)
	}
	if readsRepoRoom() {
		t.Fatal("stale groups still count after the grace period")
	}
}

func TestWebConfigValidation(t *testing.T) {
	base := func() Config {
		c := testConfig()
		c.DatabaseURL = "postgres://x"
		c.OIDCIssuer = "https://idp.example.org"
		c.Web = WebConfig{GroupsRefreshInterval: time.Hour, SessionTTL: time.Hour}
		return c
	}
	key := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	for _, tc := range []struct {
		name string
		mod  func(*Config)
		ok   bool
	}{
		{"refresh needs the key", func(*Config) {}, false},
		{"refresh with key", func(c *Config) { c.Web.TokenKey = key }, true},
		{"refresh off", func(c *Config) { c.Web.GroupsRefreshInterval = 0 }, true},
		{"bad key", func(c *Config) { c.Web.TokenKey = "c2hvcnQ=" }, false},
		{"web", func(c *Config) {
			c.Web.TokenKey, c.Web.ClientID, c.Web.RedirectURL = key, "web", "https://barcamp.example.org/auth/callback"
		}, true},
		{"web on localhost", func(c *Config) {
			c.Web.TokenKey, c.Web.ClientID, c.Web.RedirectURL = key, "web", "http://localhost:8080/auth/callback"
		}, true},
		{"web over plain http", func(c *Config) {
			c.Web.TokenKey, c.Web.ClientID, c.Web.RedirectURL = key, "web", "http://barcamp.example.org/auth/callback"
		}, false},
		{"web wrong path", func(c *Config) {
			c.Web.TokenKey, c.Web.ClientID, c.Web.RedirectURL = key, "web", "https://barcamp.example.org/callback"
		}, false},
	} {
		c := base()
		tc.mod(&c)
		if err := c.Validate(); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}
