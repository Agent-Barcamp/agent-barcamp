package agent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client"
)

// EnrolOptions configures Enrol.
type EnrolOptions struct {
	Server string
	// Name is the workstation's name; default the host name.
	Name    string
	Replace bool
	// DevPerson signs in as dev:<person>, for servers run with --dev-auth.
	DevPerson string
	ConfigDir string
	// OpenBrowser opens the sign-in page; nil uses the OS's opener.
	OpenBrowser func(string) error
	Out         io.Writer
	// Timeout bounds the wait for the browser sign-in; default 5 minutes.
	Timeout time.Duration
}

// Enrol signs the person in and enrols this workstation, then stores the
// workstation credential. It returns the credential file's path.
func Enrol(ctx context.Context, o EnrolOptions) (string, error) {
	if o.Server == "" {
		return "", errors.New("--server is required")
	}
	if o.Name == "" {
		host, _ := os.Hostname()
		o.Name = shortHostname(host)
	}
	o.Server = strings.TrimRight(o.Server, "/")
	if o.Out == nil {
		o.Out = io.Discard
	}
	if o.OpenBrowser == nil {
		o.OpenBrowser = openBrowser
	}
	if o.Timeout <= 0 {
		o.Timeout = 5 * time.Minute
	}
	token, refreshToken := "", ""
	if o.DevPerson != "" {
		token = "dev:" + o.DevPerson
	} else {
		cfg, err := client.New(o.Server, "").Config(ctx)
		if err != nil {
			return "", fmt.Errorf("reading the server's sign-in configuration: %w", err)
		}
		token, refreshToken, err = oidcLogin(ctx, cfg, o)
		if err != nil {
			return "", err
		}
	}
	resp, err := client.New(o.Server, token).EnrolWorkstation(ctx, api.EnrolWorkstationRequest{Name: o.Name, Replace: o.Replace, RefreshToken: refreshToken})
	if client.CodeOf(err) == "name_taken" {
		return "", fmt.Errorf("another of your workstations is named %q; choose another --name or pass --replace", o.Name)
	}
	if err != nil {
		return "", fmt.Errorf("enrolling: %w", err)
	}
	return SaveCredential(o.ConfigDir, Credential{Server: o.Server, WorkstationID: resp.WorkstationID, Name: o.Name, Credential: resp.Credential})
}

// shortHostname is a workstation's default name: the host name up to its
// first dot.
func shortHostname(host string) string {
	if name, _, _ := strings.Cut(host, "."); name != "" {
		return name
	}
	return "workstation"
}

type discovery struct {
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
}

func randomString(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// oidcLogin runs the authorization code flow with PKCE on a loopback
// redirect as a public client and returns the access token and, if the
// provider issued one, the refresh token.
func oidcLogin(ctx context.Context, cfg api.ServerConfig, o EnrolOptions) (string, string, error) {
	if cfg.OIDCIssuer == "" || cfg.OIDCClientID == "" {
		return "", "", errors.New("the server names no OIDC issuer or client")
	}
	httpClient := &http.Client{Timeout: 30 * time.Second}
	var disc discovery
	if err := getJSON(ctx, httpClient, strings.TrimRight(cfg.OIDCIssuer, "/")+"/.well-known/openid-configuration", &disc); err != nil {
		return "", "", fmt.Errorf("OIDC discovery: %w", err)
	}
	if disc.AuthorizationEndpoint == "" || disc.TokenEndpoint == "" {
		return "", "", errors.New("OIDC discovery names no authorization or token endpoint")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", "", err
	}
	defer listener.Close()
	redirect := fmt.Sprintf("http://127.0.0.1:%d/callback", listener.Addr().(*net.TCPAddr).Port)
	verifier := randomString(32)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	state := randomString(16)
	scopes := cfg.OIDCScopes
	if len(scopes) == 0 {
		scopes = []string{"openid", "profile", "email"}
	}
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {cfg.OIDCClientID},
		"redirect_uri":          {redirect},
		"scope":                 {strings.Join(scopes, " ")},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	sep := "?"
	if strings.Contains(disc.AuthorizationEndpoint, "?") {
		sep = "&"
	}
	authURL := disc.AuthorizationEndpoint + sep + q.Encode()

	type result struct {
		code string
		err  error
	}
	results := make(chan result, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		v := r.URL.Query()
		var res result
		switch {
		case v.Get("state") != state:
			res.err = errors.New("the sign-in answered with a wrong state")
		case v.Get("error") != "":
			res.err = fmt.Errorf("sign-in refused: %s %s", v.Get("error"), v.Get("error_description"))
		case v.Get("code") == "":
			res.err = errors.New("the sign-in answered without a code")
		default:
			res.code = v.Get("code")
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if res.err != nil {
			fmt.Fprintf(w, "<p>Agent Barcamp sign-in failed: %s</p>", html.EscapeString(res.err.Error()))
		} else {
			fmt.Fprint(w, "<p>Agent Barcamp: signed in. You can close this tab.</p>")
		}
		select {
		case results <- res:
		default:
		}
	})}
	go func() { _ = srv.Serve(listener) }()
	defer func() {
		// the browser may still be reading the page
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		if srv.Shutdown(ctx) != nil {
			_ = srv.Close()
		}
	}()

	fmt.Fprintf(o.Out, "Open this page to sign in:\n\n  %s\n\n", authURL)
	if err := o.OpenBrowser(authURL); err != nil {
		fmt.Fprintf(o.Out, "(could not open a browser: %v)\n", err)
	}
	var res result
	select {
	case res = <-results:
	case <-ctx.Done():
		return "", "", ctx.Err()
	case <-time.After(o.Timeout):
		return "", "", errors.New("timed out waiting for the browser sign-in")
	}
	if res.err != nil {
		return "", "", res.err
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {res.code},
		"redirect_uri":  {redirect},
		"client_id":     {cfg.OIDCClientID},
		"code_verifier": {verifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, disc.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()
	var tokens struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		Error        string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tokens); err != nil || resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("token request answered %d %s", resp.StatusCode, tokens.Error)
	}
	if tokens.AccessToken == "" {
		return "", "", errors.New("the token answer holds no access token")
	}
	return tokens.AccessToken, tokens.RefreshToken, nil
}

func getJSON(ctx context.Context, c *http.Client, u string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %d", u, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

func openBrowser(u string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
