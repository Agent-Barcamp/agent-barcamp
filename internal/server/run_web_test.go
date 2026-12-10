package server

import (
	"testing"
	"time"
)

func TestHumanDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		90 * 24 * time.Hour: "90 days",
		24 * time.Hour:      "1 day",
		12 * time.Hour:      "12h",
		90 * time.Minute:    "1h30m",
		30 * time.Minute:    "30m",
		10 * time.Second:    "10s",
	} {
		if got := humanDuration(d); got != want {
			t.Errorf("humanDuration(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestIdentityClients(t *testing.T) {
	c := testConfig()
	c.OIDCIssuer, c.OIDCClientID = "https://idp.example.org", "cli"
	var d Deps
	web, err := c.identityClients(&d)
	if err != nil || web != nil || d.WorkstationTokens == nil || d.WebTokens != nil || d.Sealer != nil {
		t.Fatalf("without web: %v %v %+v", web, err, d)
	}
	c.Web = WebConfig{ClientID: "web", RedirectURL: "https://x/auth/callback", TokenKey: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}
	d = Deps{}
	web, err = c.identityClients(&d)
	if err != nil || web == nil || d.WebTokens == nil || d.Sealer == nil {
		t.Fatalf("with web: %v %v %+v", web, err, d)
	}
}
