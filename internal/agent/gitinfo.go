package agent

import (
	"context"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// DefaultTicketPattern finds a ticket key such as PROJ-123 in a branch name.
const DefaultTicketPattern = `[A-Z][A-Z0-9]+-\d+`

// WorkContext is what a session works on.
type WorkContext struct {
	Repo   string
	Branch string
	Ticket string
}

// resolveWork reads the repository path (group/project, from the Git remote
// of cwd), the branch and the ticket key in the branch name.
func resolveWork(ctx context.Context, cwd string, ticket *regexp.Regexp) WorkContext {
	if cwd == "" {
		return WorkContext{}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	git := func(args ...string) string {
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", cwd}, args...)...).Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	var w WorkContext
	remote := git("remote", "get-url", "origin")
	if remote == "" {
		if remotes := strings.Fields(git("remote")); len(remotes) > 0 {
			remote = git("remote", "get-url", remotes[0])
		}
	}
	w.Repo = RepoPath(remote)
	// empty on a detached HEAD
	w.Branch = git("symbolic-ref", "--short", "-q", "HEAD")
	w.Ticket = TicketKey(w.Branch, ticket)
	return w
}

// TicketKey returns the first match of pattern in branch, or "".
func TicketKey(branch string, pattern *regexp.Regexp) string {
	if pattern == nil || branch == "" {
		return ""
	}
	return pattern.FindString(branch)
}

var scpLike = regexp.MustCompile(`^(?:[^@/]+@)?[^/:]+:(.+)$`)

// RepoPath normalises a Git remote URL to the repository's path, such as
// group/subgroup/project; local paths give "".
func RepoPath(remote string) string {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return ""
	}
	var path string
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil || u.Scheme == "file" || u.Host == "" {
			return ""
		}
		path = u.Path
	} else if strings.HasPrefix(remote, "/") || strings.HasPrefix(remote, ".") {
		return ""
	} else if m := scpLike.FindStringSubmatch(remote); m != nil {
		path = m[1]
	} else {
		return ""
	}
	path = strings.Trim(path, "/")
	path = strings.TrimSuffix(path, ".git")
	path = strings.TrimPrefix(path, "~")
	return strings.Trim(path, "/")
}
