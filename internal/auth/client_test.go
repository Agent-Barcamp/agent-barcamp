package auth

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/Agent-Barcamp/agent-barcamp/internal/oidctest"
)

// signIn runs the browser's part of the code flow against the fake
// provider and returns the code it sends back.
func signIn(t *testing.T, c *Client, state, verifier, nonce string) string {
	t.Helper()
	u, err := c.AuthCodeURL(context.Background(), state, verifier, nonce)
	if err != nil {
		t.Fatal(err)
	}
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noFollow.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("authorize: status %d", resp.StatusCode)
	}
	back, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if back.Query().Get("state") != state {
		t.Fatalf("state %q", back.Query().Get("state"))
	}
	return back.Query().Get("code")
}

func TestClientSignInAndRefresh(t *testing.T) {
	for _, tc := range []struct {
		name, secret string
	}{{"confidential", "s3cret"}, {"public", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			p := oidctest.New(t)
			p.AddClient("web", tc.secret)
			p.SetUser("alice", oidctest.User{Name: "Alice", Groups: []string{"/devs", "ops"}})
			p.SignInAs("alice")
			c := NewClient(ClientConfig{
				Issuer: p.URL, ClientID: "web", ClientSecret: tc.secret, RedirectURL: "https://barcamp.example.org/auth/callback",
				Scopes: []string{"openid", "offline_access"},
			})
			ctx := context.Background()
			verifier := oauth2.GenerateVerifier()
			code := signIn(t, c, "st", verifier, "n1")
			claims, tokens, err := c.Exchange(ctx, code, verifier, "n1")
			if err != nil {
				t.Fatal(err)
			}
			if claims.Person != "alice" || claims.DisplayName != "Alice" || !slices.Equal(claims.Groups, []string{"devs", "ops"}) {
				t.Fatalf("claims %+v", claims)
			}
			if tokens.RefreshToken == "" {
				t.Fatal("no refresh token with offline_access")
			}

			p.SetUser("alice", oidctest.User{Name: "Alice", Groups: []string{"ops"}})
			fresh, next, err := c.Refresh(ctx, tokens.RefreshToken)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(fresh.Groups, []string{"ops"}) || next == "" || next == tokens.RefreshToken {
				t.Fatalf("refresh: %+v %q", fresh, next)
			}
			// The rotated-out token no longer works.
			if _, _, err := c.Refresh(ctx, tokens.RefreshToken); !errors.Is(err, ErrRefresh) {
				t.Fatalf("old refresh token: %v", err)
			}
			// Without an ID token in the refresh response the userinfo
			// endpoint answers.
			p.OmitIDTokenOnRefresh(true)
			p.SetUser("alice", oidctest.User{Groups: []string{"admins"}})
			fresh, _, err = c.Refresh(ctx, next)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(fresh.Groups, []string{"admins"}) {
				t.Fatalf("userinfo refresh: %+v", fresh)
			}
		})
	}
}

func TestClientExchangeRejects(t *testing.T) {
	p := oidctest.New(t)
	p.AddClient("web", "s3cret")
	p.SignInAs("alice")
	c := NewClient(ClientConfig{Issuer: p.URL, ClientID: "web", ClientSecret: "s3cret", RedirectURL: "https://x/cb", Scopes: []string{"openid"}})
	ctx := context.Background()

	verifier := oauth2.GenerateVerifier()
	code := signIn(t, c, "st", verifier, "n1")
	if _, _, err := c.Exchange(ctx, code, oauth2.GenerateVerifier(), "n1"); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("wrong PKCE verifier: %v", err)
	}
	code = signIn(t, c, "st", verifier, "n1")
	if _, _, err := c.Exchange(ctx, code, verifier, "other-nonce"); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("wrong nonce: %v", err)
	}
	code = signIn(t, c, "st", verifier, "n1")
	wrongSecret := NewClient(ClientConfig{Issuer: p.URL, ClientID: "web", ClientSecret: "guess", RedirectURL: "https://x/cb"})
	if _, _, err := wrongSecret.Exchange(ctx, code, verifier, "n1"); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("wrong client secret: %v", err)
	}
	if _, tokens, err := c.Exchange(ctx, signIn(t, c, "st", verifier, "n2"), verifier, "n2"); err != nil || tokens.RefreshToken != "" {
		t.Errorf("without offline_access: %+v %v", tokens, err)
	}

	p.FailRefresh(true)
	rt := p.IssueRefreshToken("web", "alice")
	if _, _, err := c.Refresh(ctx, rt); !errors.Is(err, ErrRefresh) {
		t.Errorf("failing refresh: %v", err)
	}
}

func TestSealer(t *testing.T) {
	key, err := ParseSealerKey("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSealer(key)
	if err != nil {
		t.Fatal(err)
	}
	sealed := s.Seal([]byte("token"), "refresh")
	if got, err := s.Open(sealed, "refresh"); err != nil || !bytes.Equal(got, []byte("token")) {
		t.Fatalf("open: %q %v", got, err)
	}
	if s.Seal([]byte("token"), "refresh") == sealed {
		t.Error("sealing is deterministic")
	}
	if _, err := s.Open(sealed, "cookie"); !errors.Is(err, ErrSealed) {
		t.Errorf("other purpose: %v", err)
	}
	other, _ := NewSealer(bytes.Repeat([]byte{1}, SealerKeyLen))
	if _, err := other.Open(sealed, "refresh"); !errors.Is(err, ErrSealed) {
		t.Errorf("other key: %v", err)
	}
	for _, bad := range []string{"", "!!", "abc"} {
		if _, err := s.Open(bad, "refresh"); !errors.Is(err, ErrSealed) {
			t.Errorf("Open(%q): %v", bad, err)
		}
	}
	if _, err := ParseSealerKey("c2hvcnQ="); err == nil {
		t.Error("short key accepted")
	}
}

func TestFreshness(t *testing.T) {
	now := time.Now()
	g := []string{"devs"}
	if got := (Freshness{}).Groups(g, now.Add(-1000*time.Hour), now); !slices.Equal(got, g) {
		t.Errorf("zero MaxAge dropped groups")
	}
	f := Freshness{MaxAge: 25 * time.Hour}
	if got := f.Groups(g, now.Add(-24*time.Hour), now); !slices.Equal(got, g) {
		t.Errorf("fresh groups dropped")
	}
	if got := f.Groups(g, now.Add(-26*time.Hour), now); got != nil {
		t.Errorf("stale groups kept: %v", got)
	}
}

func TestOwns(t *testing.T) {
	person := Identity{Person: "alice", Groups: []string{"platform", ""}}
	if got := person.Owners(); !slices.Equal(got, []string{"alice", "team:platform"}) {
		t.Fatalf("owners %v", got)
	}
	for owner, want := range map[string]bool{"alice": true, "team:platform": true, "team:other": false, "bob": false, "team:": false} {
		if person.Owns(owner) != want {
			t.Errorf("Owns(%q) = %v", owner, !want)
		}
	}
	agent := Identity{Person: "team:platform", Groups: []string{"platform"}, Service: &Service{}}
	if agent.Owns("team:other") || !agent.Owns("team:platform") || len(agent.Owners()) != 1 {
		t.Errorf("service owners %v", agent.Owners())
	}
}

func TestIdentityContext(t *testing.T) {
	if _, ok := IdentityFrom(context.Background()); ok {
		t.Fatal("identity in empty context")
	}
	id, ok := IdentityFrom(WithIdentity(context.Background(), Identity{Person: "alice"}))
	if !ok || id.Person != "alice" {
		t.Fatalf("got %+v %v", id, ok)
	}
}
