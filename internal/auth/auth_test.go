package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/oidctest"
)

func TestNewCredential(t *testing.T) {
	c, h := NewCredential()
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil || len(raw) != 32 {
		t.Fatalf("credential %q: %d bytes, %v", c, len(raw), err)
	}
	want := sha256.Sum256([]byte(c))
	if !slices.Equal(h, want[:]) || !slices.Equal(HashCredential(c), h) {
		t.Fatal("hash mismatch")
	}
	if c2, _ := NewCredential(); c2 == c {
		t.Fatal("credentials repeat")
	}
}

func TestBearerToken(t *testing.T) {
	if tok, ok := BearerToken("Bearer abc"); !ok || tok != "abc" {
		t.Errorf("got %q %v", tok, ok)
	}
	if tok, ok := BearerToken("bearer abc"); !ok || tok != "abc" {
		t.Errorf("got %q %v", tok, ok)
	}
	for _, h := range []string{"", "Basic abc", "Bearer", "Bearer "} {
		if _, ok := BearerToken(h); ok {
			t.Errorf("BearerToken(%q) accepted", h)
		}
	}
}

func TestParseDevToken(t *testing.T) {
	c, ok := ParseDevToken("dev:alice:ops,admins")
	if !ok || c.Person != "alice" || !slices.Equal(c.Groups, []string{"ops", "admins"}) {
		t.Errorf("got %+v %v", c, ok)
	}
	c, ok = ParseDevToken("dev:bob")
	if !ok || c.Person != "bob" || len(c.Groups) != 0 {
		t.Errorf("got %+v %v", c, ok)
	}
	for _, tok := range []string{"dev:", "alice", "dev::ops"} {
		if _, ok := ParseDevToken(tok); ok {
			t.Errorf("ParseDevToken(%q) accepted", tok)
		}
	}
}

func TestOIDCVerify(t *testing.T) {
	iss := oidctest.New(t)
	v := NewOIDC(OIDCConfig{Issuer: iss.URL, Audience: "agent-barcamp", PersonClaim: "preferred_username"})
	ctx := context.Background()
	now := time.Now()
	base := map[string]any{
		"iss": iss.URL, "sub": "123", "aud": []string{"agent-barcamp", "other"},
		"exp": now.Add(time.Hour).Unix(), "iat": now.Unix(),
		"preferred_username": "alice", "name": "Alice A.", "groups": []string{"/ops", "dev"},
	}
	c, err := v.Verify(ctx, iss.Sign(base))
	if err != nil {
		t.Fatal(err)
	}
	if c.Person != "alice" || c.DisplayName != "Alice A." || !slices.Equal(c.Groups, []string{"ops", "dev"}) {
		t.Errorf("claims %+v", c)
	}

	bad := func(name string, mutate func(m map[string]any)) {
		t.Helper()
		m := map[string]any{}
		for k, v := range base {
			m[k] = v
		}
		mutate(m)
		if _, err := v.Verify(ctx, iss.Sign(m)); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("%s: want ErrUnauthenticated, got %v", name, err)
		}
	}
	bad("wrong audience", func(m map[string]any) { m["aud"] = "someone-else" })
	bad("expired", func(m map[string]any) { m["exp"] = now.Add(-time.Hour).Unix() })
	bad("wrong issuer", func(m map[string]any) { m["iss"] = "https://evil.example.org" })
	bad("no person", func(m map[string]any) { delete(m, "preferred_username") })

	other := oidctest.New(t)
	forged := other.Sign(map[string]any{"iss": iss.URL, "aud": "agent-barcamp",
		"exp": now.Add(time.Hour).Unix(), "preferred_username": "mallory"})
	if _, err := v.Verify(ctx, forged); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("forged signature: want ErrUnauthenticated, got %v", err)
	}
}

func TestNoServiceAccounts(t *testing.T) {
	if _, err := (NoServiceAccounts{}).Review(context.Background(), "a.b.c"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal(err)
	}
	if !LooksLikeJWT("a.b.c") || LooksLikeJWT("abc") {
		t.Fatal("LooksLikeJWT wrong")
	}
}
