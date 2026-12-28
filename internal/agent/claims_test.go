package agent

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// What barcamp_working_on claimed is kept with the session, over a restart
// of the helper.
func TestToolClaimsSurviveARestart(t *testing.T) {
	ts := realServer(t)
	h := helperFor(t, ts.URL, "alice")
	h.register(t, api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "a-1", Cwd: t.TempDir(), PID: os.Getpid()})
	at := time.Date(2026, 12, 10, 8, 0, 0, 123456000, time.UTC)
	ctx := context.Background()
	if err := h.local.Do(ctx, http.MethodPut, "/v1/sessions/a-1/claims",
		api.HelperClaims{Claims: map[string]time.Time{"r1": at}}, nil); err != nil {
		t.Fatal(err)
	}
	h.stop()
	again := startHelperAt(t, nil, h.agent.cfg.Paths, nil)
	var got api.HelperClaims
	if err := again.local.Do(ctx, http.MethodGet, "/v1/sessions/a-1/claims", nil, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Claims) != 1 || !got.Claims["r1"].Equal(at) {
		t.Fatalf("claims %+v", got.Claims)
	}
}

// ClaimingSession is a helper on the real server with a session in a
// checkout that has ci/pipeline and docs, for the test beside this package,
// which drives it through the MCP tools.
func ClaimingSession(t *testing.T) (*Local, string) {
	t.Helper()
	h := helperFor(t, realServer(t).URL, "alice")
	repo := gitRepo(t, "git@git.example.org:acme/api.git", "feat/login")
	for _, dir := range []string{"ci/pipeline", "docs"} {
		if err := os.MkdirAll(filepath.Join(repo, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	reg := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "a-1", Cwd: repo, PID: os.Getpid()})
	return h.local, reg.Session.ID
}
