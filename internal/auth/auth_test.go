package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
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

// testIssuer is an OIDC issuer that signs tokens with a fresh RSA key and
// publishes the key through discovery and JWKS.
type testIssuer struct {
	srv *httptest.Server
	key *rsa.PrivateKey
}

func newTestIssuer(t *testing.T) *testIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	iss := &testIssuer{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                iss.srv.URL,
			"jwks_uri":                              iss.srv.URL + "/jwks",
			"authorization_endpoint":                iss.srv.URL + "/auth",
			"token_endpoint":                        iss.srv.URL + "/token",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		b64 := base64.RawURLEncoding.EncodeToString
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{
			"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k1",
			"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	iss.srv = httptest.NewServer(mux)
	t.Cleanup(iss.srv.Close)
	return iss
}

func (iss *testIssuer) sign(t *testing.T, claims map[string]any) string {
	t.Helper()
	b64 := base64.RawURLEncoding.EncodeToString
	header, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": "k1"})
	payload, _ := json.Marshal(claims)
	signing := b64(header) + "." + b64(payload)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, iss.key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + b64(sig)
}

func TestOIDCVerify(t *testing.T) {
	iss := newTestIssuer(t)
	v := NewOIDC(OIDCConfig{Issuer: iss.srv.URL, Audience: "agent-barcamp", PersonClaim: "preferred_username"})
	ctx := context.Background()
	now := time.Now()
	base := map[string]any{
		"iss": iss.srv.URL, "sub": "123", "aud": []string{"agent-barcamp", "other"},
		"exp": now.Add(time.Hour).Unix(), "iat": now.Unix(),
		"preferred_username": "alice", "name": "Alice A.", "groups": []string{"/ops", "dev"},
	}
	c, err := v.Verify(ctx, iss.sign(t, base))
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
		if _, err := v.Verify(ctx, iss.sign(t, m)); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("%s: want ErrUnauthenticated, got %v", name, err)
		}
	}
	bad("wrong audience", func(m map[string]any) { m["aud"] = "someone-else" })
	bad("expired", func(m map[string]any) { m["exp"] = now.Add(-time.Hour).Unix() })
	bad("wrong issuer", func(m map[string]any) { m["iss"] = "https://evil.example.org" })
	bad("no person", func(m map[string]any) { delete(m, "preferred_username") })

	other := newTestIssuer(t)
	forged := other.sign(t, map[string]any{"iss": iss.srv.URL, "aud": "agent-barcamp",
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
