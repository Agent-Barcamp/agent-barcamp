package hook

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// TrailerKey is the commit trailer that links a commit to its session.
const TrailerKey = "Agent-Session"

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

// PrepareCommitMsg implements `agent-barcamp hook git prepare-commit-msg
// <file> [source]`: it adds an Agent-Session trailer naming the server id
// of the session that works in the repository, the one whose hook ran last.
// Without a helper or such a session it leaves the message alone. dir is
// the directory git runs the hook in, the work tree's top level.
func PrepareCommitMsg(ctx context.Context, paths agent.Paths, dir, file, source string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	top, err := gitOutput(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(top); err == nil {
		top = resolved
	}
	// a commit never starts a helper
	var hs api.HelperSession
	err = agent.Dial(paths.Socket).Do(ctx, http.MethodGet, "/v1/sessions/resolve?cwd="+url.QueryEscape(top), nil, &hs)
	if err != nil || hs.SessionID == "" {
		// no helper runs, or no session works here: nothing to name
		return nil
	}
	_, err = gitOutput(ctx, dir, "interpret-trailers", "--in-place", "--if-exists", "addIfDifferent",
		"--trailer", TrailerKey+": "+hs.SessionID, file)
	return err
}

// hookMarker identifies the prepare-commit-msg hook this command installs.
const hookMarker = "# agent-barcamp prepare-commit-msg hook"

// chainedName is where an existing hook moves; the installed hook runs it
// first.
const chainedName = "prepare-commit-msg.local"

func hookScript(exe string) string {
	return `#!/bin/sh
` + hookMarker + `
# Adds an Agent-Session trailer that links the commit to the agent session
# working in this repository. Installed by: agent-barcamp git install-hook
hook_dir=${0%/*}
if [ -x "$hook_dir/` + chainedName + `" ]; then
  "$hook_dir/` + chainedName + `" "$@" || exit $?
fi
exe=` + shellQuote(exe) + `
[ -x "$exe" ] || exe=$(command -v agent-barcamp) || exit 0
"$exe" hook git prepare-commit-msg "$@" || true
exit 0
`
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// InstallGitHook installs the prepare-commit-msg hook in the repository
// that contains dir. An existing hook of another origin moves to
// prepare-commit-msg.local and keeps running first; an earlier copy of this
// hook is replaced. It returns the hook's path.
func InstallGitHook(ctx context.Context, dir, exe string) (string, error) {
	hooks, err := gitOutput(ctx, dir, "rev-parse", "--git-path", "hooks")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(hooks) {
		hooks = filepath.Join(dir, hooks)
	}
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(hooks, "prepare-commit-msg")
	if data, err := os.ReadFile(path); err == nil && !bytes.Contains(data, []byte(hookMarker)) {
		chained := filepath.Join(hooks, chainedName)
		if _, err := os.Stat(chained); err == nil {
			return "", fmt.Errorf("both %s and %s exist; merge them by hand first", path, chained)
		}
		if err := os.Rename(path, chained); err != nil {
			return "", err
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(hookScript(exe)), 0o755); err != nil {
		return "", err
	}
	return path, os.Rename(tmp, path)
}
