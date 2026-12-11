package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// enrolment is the state of the sign-in a session asked for
// (POST /v1/enrol).
type enrolment struct {
	running   bool
	server    string
	signInURL string
	err       string // why the last sign-in failed
}

var (
	errBadServerURL = errors.New("the server URL must be https, or http on localhost")
	errEnrolRunning = errors.New("a sign-in is already under way")
	errNoServer     = errors.New("no Agent Barcamp server is configured on this workstation: name its server URL")
)

// enrolServer is the server a sign-in goes to: the one named, else the
// configured one, else the one the workstation is enrolled with.
func (a *Agent) enrolServer(named string) (string, error) {
	if strings.TrimSpace(named) != "" {
		return named, nil
	}
	if a.cfg.Server != "" {
		return a.cfg.Server, nil
	}
	if s := DefaultServer(a.cfg.Paths.Config, os.Getenv); s != "" {
		return s, nil
	}
	a.serverClient()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cred != nil {
		return a.cred.Server, nil
	}
	return "", errNoServer
}

// enrolledElsewhereError refuses a sign-in with another server than the one
// the workstation is enrolled with.
type enrolledElsewhereError struct{ server string }

func (e *enrolledElsewhereError) Error() string {
	return fmt.Sprintf("this workstation is enrolled with %s; pass replace to enrol with another server", e.server)
}

// signInURLWait bounds how long POST /v1/enrol waits for the sign-in page,
// so that its answer can name the page for people without a browser.
const signInURLWait = 2 * time.Second

// serverURL checks a server URL and returns it without a trailing slash.
func serverURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Hostname() == "" {
		return "", fmt.Errorf("%w: %q", errBadServerURL, raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if ip := net.ParseIP(u.Hostname()); u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", fmt.Errorf("%w: %q", errBadServerURL, raw)
		}
	default:
		return "", fmt.Errorf("%w: %q", errBadServerURL, raw)
	}
	return u.String(), nil
}

// StartEnrol starts the sign-in of POST /v1/enrol in the background. It
// reports whether a sign-in started; without one the workstation is
// already enrolled with that server.
func (a *Agent) StartEnrol(req api.HelperEnrolRequest) (api.EnrolStatus, bool, error) {
	named, err := a.enrolServer(req.Server)
	if err != nil {
		return api.EnrolStatus{}, false, err
	}
	server, err := serverURL(named)
	if err != nil {
		return api.EnrolStatus{}, false, err
	}
	a.serverClient()
	a.mu.Lock()
	if a.enrol.running {
		a.mu.Unlock()
		return api.EnrolStatus{}, false, errEnrolRunning
	}
	if a.cred != nil && !req.Replace {
		defer a.mu.Unlock()
		if a.cred.Server != server {
			return api.EnrolStatus{}, false, &enrolledElsewhereError{a.cred.Server}
		}
		return a.enrolStatusLocked(), false, nil
	}
	a.enrol = enrolment{running: true, server: server}
	ctx := a.ctx
	a.mu.Unlock()

	pageKnown := make(chan struct{})
	go a.enrolWith(ctx, server, req, pageKnown)
	select {
	case <-pageKnown:
	case <-time.After(signInURLWait):
	}
	return a.EnrolStatus(), true, nil
}

// enrolWith runs the sign-in and, once the credential is stored, serves
// the new server; pageKnown closes when the sign-in page is known or the
// sign-in ended.
func (a *Agent) enrolWith(ctx context.Context, server string, req api.HelperEnrolRequest, pageKnown chan struct{}) {
	var once sync.Once
	known := func() { once.Do(func() { close(pageKnown) }) }
	defer known()
	open := a.cfg.OpenBrowser
	if open == nil {
		open = openBrowser
	}
	path, err := Enrol(ctx, EnrolOptions{
		Server: server, Name: req.Name, Replace: req.Replace, ConfigDir: a.cfg.Paths.Config,
		Out: a.cfg.Log,
		OpenBrowser: func(u string) error {
			a.mu.Lock()
			a.enrol.signInURL = u
			a.mu.Unlock()
			known()
			return open(u)
		},
	})
	a.mu.Lock()
	a.enrol.running, a.enrol.signInURL = false, ""
	if err != nil {
		a.enrol.err = err.Error()
		a.mu.Unlock()
		a.log.Printf("enrolling with %s: %v", server, err)
		return
	}
	a.enrol.err = ""
	if req.Replace {
		// the workstation serves one server; a replaced one's credential goes
		for _, other := range credentialFiles(a.cfg.Paths.Config) {
			if other != path {
				_ = os.Remove(other)
			}
		}
	}
	a.cfg.Server = server
	a.cred, a.srv = nil, nil
	if a.dropStream != nil {
		a.dropStream()
	}
	a.mu.Unlock()
	a.log.Printf("enrolled with %s", server)
	for _, ch := range []chan struct{}{a.credWake, a.beatNow} {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// EnrolStatus returns the enrolment state of GET /v1/enrol.
func (a *Agent) EnrolStatus() api.EnrolStatus {
	a.serverClient()
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.enrolStatusLocked()
}

func (a *Agent) enrolStatusLocked() api.EnrolStatus {
	switch {
	case a.enrol.running:
		return api.EnrolStatus{State: api.EnrolRunning, Server: a.enrol.server, SignInURL: a.enrol.signInURL}
	case a.cred != nil:
		return api.EnrolStatus{State: api.EnrolDone, Server: a.cred.Server}
	case a.enrol.err != "":
		return api.EnrolStatus{State: api.EnrolFailed, Server: a.enrol.server, Error: a.enrol.err}
	}
	return api.EnrolStatus{State: api.EnrolNone}
}
