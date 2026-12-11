package agent

import (
	"context"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// workContext is what a session works on: its repository, the key of
// access control, and its branch.
type workContext struct {
	Repo   string
	Branch string
}

// gitTimeout bounds the git commands of one resolveWork.
const gitTimeout = 3 * time.Second

// git runs git in dir and returns its trimmed output, "" on failure.
func git(ctx context.Context, dir string, args ...string) string {
	out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// resolveWork reads the repository path (from the Git remote of cwd as
// configured) and the branch.
func resolveWork(ctx context.Context, cwd string, repo repositorySettings) workContext {
	if cwd == "" {
		return workContext{}
	}
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	remote := ""
	if repo.Remote != "" {
		remote = git(ctx, cwd, "remote", "get-url", repo.Remote)
	} else if remote = git(ctx, cwd, "remote", "get-url", "origin"); remote == "" {
		if remotes := strings.Fields(git(ctx, cwd, "remote")); len(remotes) > 0 {
			remote = git(ctx, cwd, "remote", "get-url", remotes[0])
		}
	}
	return workContext{
		Repo: repo.rewrite(RepoPath(remote)),
		// empty on a detached HEAD
		Branch: git(ctx, cwd, "symbolic-ref", "--short", "-q", "HEAD"),
	}
}

// rewrite applies the configured path rewrite: a path that matches the
// pattern becomes the expansion of the replacement ($1 by default); other
// paths stay.
func (r repositorySettings) rewrite(path string) string {
	if r.Pattern == "" || path == "" {
		return path
	}
	re, err := regexp.Compile(r.Pattern)
	if err != nil {
		return path
	}
	m := re.FindStringSubmatchIndex(path)
	if m == nil {
		return path
	}
	replace := r.Replace
	if replace == "" {
		replace = "$1"
	}
	return strings.Trim(string(re.ExpandString(nil, replace, path, m)), "/")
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
