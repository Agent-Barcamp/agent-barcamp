package agent

import (
	"context"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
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
	return workContext{
		Repo:   repoOf(ctx, cwd, repo),
		Branch: branchIn(ctx, cwd),
	}
}

// branchIn reads the branch checked out in dir: "" outside a repository
// and on a detached HEAD.
func branchIn(ctx context.Context, dir string) string {
	if dir == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	return git(ctx, dir, "symbolic-ref", "--short", "-q", "HEAD")
}

// repoOf reads the repository path of dir from its Git remote: the
// configured remote, else origin, else the first one, normalised and
// rewritten as configured. It is "" outside a repository and for a
// repository without remotes.
func repoOf(ctx context.Context, dir string, repo repositorySettings) string {
	remote := ""
	if repo.Remote != "" {
		remote = git(ctx, dir, "remote", "get-url", repo.Remote)
	} else if remote = git(ctx, dir, "remote", "get-url", "origin"); remote == "" {
		if remotes := strings.Fields(git(ctx, dir, "remote")); len(remotes) > 0 {
			remote = git(ctx, dir, "remote", "get-url", remotes[0])
		}
	}
	return repo.rewrite(RepoPath(remote))
}

// repoCacheTTL is how long a repoResolver keeps an answer, so that a
// directory that became a repository, or changed its remote, is seen.
const repoCacheTTL = 5 * time.Minute

// repoCacheMax bounds the answers a repoResolver keeps.
const repoCacheMax = 4096

// repoResolver finds the repositories of paths the transcript names. It
// asks Git once per directory for the top level of its working tree and
// once per working tree for the remote, and keeps both answers for
// repoCacheTTL.
type repoResolver struct {
	mu       sync.Mutex
	settings repositorySettings
	// tops maps directories, and repos working trees, to answers.
	tops, repos map[string]cachedAnswer
}

type cachedAnswer struct {
	value string
	at    time.Time
}

// lookup returns the answer m keeps for key, or fills it in.
func (c *repoResolver) lookup(m map[string]cachedAnswer, key string, fill func() string) string {
	c.mu.Lock()
	if v, ok := m[key]; ok && time.Since(v.at) < repoCacheTTL {
		c.mu.Unlock()
		return v.value
	}
	c.mu.Unlock()
	value := fill()
	c.mu.Lock()
	if len(m) >= repoCacheMax {
		clear(m)
	}
	m[key] = cachedAnswer{value, time.Now()}
	c.mu.Unlock()
	return value
}

// resolve returns the repositories of paths, sorted and each once, never
// nil. A path is a file or a directory; one that does not exist (any
// more) counts as its nearest existing parent directory. Paths from the
// home directory (~/) are expanded.
func (c *repoResolver) resolve(ctx context.Context, settings repositorySettings, paths []string) []string {
	out := []string{}
	for _, p := range paths {
		_, repo := c.workTree(ctx, settings, existingDir(p))
		if repo != "" && !slices.Contains(out, repo) {
			out = append(out, repo)
		}
	}
	slices.Sort(out)
	return out
}

// workTree returns the top of the working tree of an existing directory and
// its repository; "" for what is in none.
func (c *repoResolver) workTree(ctx context.Context, settings repositorySettings, dir string) (top, repo string) {
	if dir == "" {
		return "", ""
	}
	c.mu.Lock()
	if c.tops == nil || c.settings != settings {
		c.settings, c.tops, c.repos = settings, map[string]cachedAnswer{}, map[string]cachedAnswer{}
	}
	tops, repos := c.tops, c.repos
	c.mu.Unlock()
	top = c.lookup(tops, dir, func() string {
		gctx, cancel := context.WithTimeout(ctx, gitTimeout)
		defer cancel()
		return git(gctx, dir, "rev-parse", "--show-toplevel")
	})
	if top == "" {
		return "", ""
	}
	return top, c.lookup(repos, top, func() string {
		gctx, cancel := context.WithTimeout(ctx, gitTimeout)
		defer cancel()
		return repoOf(gctx, top, settings)
	})
}

// locate returns the repository of an absolute file path, the top of its
// working tree and the path below it; all "" outside a repository.
func (c *repoResolver) locate(ctx context.Context, settings repositorySettings, path string) (repo, top, rel string) {
	dir := existingDir(path)
	top, repo = c.workTree(ctx, settings, dir)
	if repo == "" {
		return "", "", ""
	}
	// git names the top with its links resolved
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", "", ""
	}
	below, err := filepath.Rel(dir, filepath.Clean(path))
	if err != nil {
		return "", "", ""
	}
	in := relativePaths(top, []string{filepath.Join(real, below)})
	if len(in) == 0 || in[0] == "." {
		return repo, top, ""
	}
	return repo, top, in[0]
}

// existingDir returns the directory a path names, or the nearest existing
// directory above it; "" for a relative path.
func existingDir(p string) string {
	if strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		p = filepath.Join(home, p[2:])
	}
	if !filepath.IsAbs(p) {
		return ""
	}
	for p = filepath.Clean(p); ; p = filepath.Dir(p) {
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			return p
		}
		if p == filepath.Dir(p) {
			return ""
		}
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
