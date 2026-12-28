package agent

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
)

// fakeIssuer is an OIDC provider that signs everyone in at once and checks
// PKCE.
func fakeIssuer(t *testing.T, accessToken string) *httptest.Server {
	t.Helper()
	challenges := map[string]string{}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"authorization_endpoint": srv.URL + "/authorize",
				"token_endpoint":         srv.URL + "/token",
			})
		case "/authorize":
			q := r.URL.Query()
			if q.Get("client_id") != "barcamp-cli" || q.Get("code_challenge_method") != "S256" || q.Get("response_type") != "code" {
				http.Error(w, "bad request", 400)
				return
			}
			challenges["code-1"] = q.Get("code_challenge")
			back, _ := url.Parse(q.Get("redirect_uri"))
			back.RawQuery = url.Values{"code": {"code-1"}, "state": {q.Get("state")}}.Encode()
			http.Redirect(w, r, back.String(), http.StatusFound)
		case "/token":
			_ = r.ParseForm()
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if challenges[r.Form.Get("code")] != base64.RawURLEncoding.EncodeToString(sum[:]) {
				w.WriteHeader(400)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": accessToken, "token_type": "Bearer",
				"refresh_token": "rt-" + accessToken})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestEnrolWithOIDC(t *testing.T) {
	issuer := fakeIssuer(t, "at-alice")
	server := fake.New(t)
	server.SetConfig(api.ServerConfig{OIDCIssuer: issuer.URL, OIDCClientID: "barcamp-cli", OIDCScopes: []string{"openid"}})
	server.AddOIDCToken("at-alice", "alice")
	dir := t.TempDir()
	// the "browser" follows the redirects to the loopback callback
	browser := func(u string) error {
		go func() {
			resp, err := http.Get(u)
			if err == nil {
				resp.Body.Close()
			}
		}()
		return nil
	}
	path, err := Enrol(context.Background(), EnrolOptions{Server: server.URL, Name: "laptop", ConfigDir: dir, OpenBrowser: browser})
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("credential file %s: %v %v", path, info.Mode(), err)
	}
	c, err := LoadCredential(dir, "")
	if err != nil || c.Credential == "" || c.Name != "laptop" || c.Server != server.URL {
		t.Fatalf("credential = %+v, %v", c, err)
	}
	// the server gets the refresh token to keep the person's groups fresh
	if got := server.EnrolRefreshToken(); got != "rt-at-alice" {
		t.Fatalf("enrolment refresh token = %q", got)
	}

	// the same name again needs --replace
	_, err = Enrol(context.Background(), EnrolOptions{Server: server.URL, Name: "laptop", ConfigDir: dir, OpenBrowser: browser})
	if err == nil || !strings.Contains(err.Error(), "--replace") {
		t.Fatalf("second enrol = %v, want a hint at --replace", err)
	}
	if _, err := Enrol(context.Background(), EnrolOptions{Server: server.URL, Name: "laptop", Replace: true, ConfigDir: dir, OpenBrowser: browser}); err != nil {
		t.Fatal(err)
	}
}

// A refused sign-in ends at once, while the browser may still wait for the
// page that says so.
func TestSignInPageArrives(t *testing.T) {
	issuer := fakeIssuer(t, "at-alice")
	cfg := api.ServerConfig{OIDCIssuer: issuer.URL, OIDCClientID: "barcamp-cli"}
	for range 300 {
		page := make(chan error, 1)
		browser := func(u string) error {
			auth, err := url.Parse(u)
			if err != nil {
				return err
			}
			go func() {
				resp, err := http.Get(auth.Query().Get("redirect_uri") + "?error=access_denied&state=" + auth.Query().Get("state"))
				if err == nil {
					_, err = io.ReadAll(resp.Body)
					resp.Body.Close()
				}
				page <- err
			}()
			return nil
		}
		_, _, err := oidcLogin(context.Background(), cfg, EnrolOptions{Out: io.Discard, OpenBrowser: browser, Timeout: 10 * time.Second})
		if err == nil || !strings.Contains(err.Error(), "access_denied") {
			t.Fatalf("sign-in = %v, want access_denied", err)
		}
		if err := <-page; err != nil {
			t.Fatalf("the page did not arrive: %v", err)
		}
	}
}

func TestEnrolWithDevPerson(t *testing.T) {
	server := fake.New(t)
	dir := t.TempDir()
	if _, err := Enrol(context.Background(), EnrolOptions{Server: server.URL + "/", Name: "box", DevPerson: "bob", ConfigDir: dir}); err != nil {
		t.Fatal(err)
	}
	c, err := LoadCredential(dir, server.URL)
	if err != nil || c.Credential == "" {
		t.Fatalf("credential = %+v, %v", c, err)
	}
}

func TestLoadCredentialNotEnrolled(t *testing.T) {
	if _, err := LoadCredential(t.TempDir(), ""); err != errNotEnrolled {
		t.Fatalf("err = %v", err)
	}
}
