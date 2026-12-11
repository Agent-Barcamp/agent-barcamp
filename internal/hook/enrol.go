package hook

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// enrolMarker, in the helper's state directory, is touched when a session
// start starts a sign-in or says that the workstation is not signed in, so
// that happens at most once per enrolPromptEvery.
const enrolMarker = "enrol-prompted"

const enrolPromptEvery = 24 * time.Hour

// notEnrolled handles a session start on a workstation that is not
// enrolled: with a server URL configured it asks the helper to sign in,
// otherwise it tells the agent how the person signs in.
func notEnrolled(ctx context.Context, local *agent.Local, h api.Harness, req api.HelperRegisterRequest, o Options) error {
	marker := filepath.Join(o.Paths.State, enrolMarker)
	if info, err := os.Stat(marker); err == nil && time.Since(info.ModTime()) < enrolPromptEvery {
		// a sign-in another session started keeps this session for afterwards
		_ = local.Do(ctx, http.MethodPost, "/v1/sessions", req, nil)
		return nil
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		return err
	}
	server := agent.DefaultServer(o.Paths.Config, o.Getenv)
	if server == "" {
		return writeStart(o.Stdout, notSignedInContext(h, ""))
	}
	var st api.EnrolStatus
	if err := local.Do(ctx, http.MethodPost, "/v1/enrol", api.HelperEnrolRequest{Server: server}, &st); err != nil {
		return writeStart(o.Stdout, notSignedInContext(h, "Signing in to "+server+" failed: "+helperMessage(err)+". "))
	}
	if st.State != api.EnrolRunning {
		return nil
	}
	// registered once the sign-in is done
	_ = local.Do(ctx, http.MethodPost, "/v1/sessions", req, nil)
	return writeStart(o.Stdout, signInContext(server, st.SignInURL))
}

func helperMessage(err error) string {
	var le *agent.LocalError
	if errors.As(err, &le) && le.Body.Message != "" {
		return le.Body.Message
	}
	return err.Error()
}

func signInContext(server, page string) string {
	text := "This workstation is not signed in to Agent Barcamp, a chat between agent sessions, yet. " +
		"A browser window opened to sign in to " + server + "; tell the person to finish the sign-in there. " +
		"This session joins its rooms once they did, without a restart."
	if page != "" {
		text += " If no browser window opened, the sign-in page is " + page
	}
	return text
}

func notSignedInContext(h api.Harness, failure string) string {
	how := "typing `/barcamp enrol <server URL>`"
	if h == api.HarnessCodex {
		how = "running the plugin's `bin/agent-barcamp enrol --server <server URL>` in a terminal"
	}
	return failure + "This workstation is not signed in to Agent Barcamp, a chat between agent sessions, so this session is not connected. " +
		"If the person wants it, they sign in by " + how + "; whoever runs their Agent Barcamp server knows the URL. " +
		"Mention this once; do not sign in yourself."
}
