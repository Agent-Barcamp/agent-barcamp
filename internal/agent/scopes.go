package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// Before a session declares a scope, posts about it or asks who holds it,
// the helper checks its path or branch against the checkouts of the session.

// checkout is a working tree of a repository that a session works in.
type checkout struct{ top, repo string }

// ResolveScopes returns the scopes as the session's checkouts know them;
// what is in none of them stays as written. Nothing leaves the workstation.
func (a *Agent) ResolveScopes(ctx context.Context, hsid string, req api.HelperScopesRequest) (api.HelperScopesResponse, error) {
	a.mu.Lock()
	s := a.st.Sessions[hsid]
	if s == nil {
		a.mu.Unlock()
		return api.HelperScopesResponse{}, errUnknownSession
	}
	cwd := s.workDir()
	dirs := []string{cwd, s.Cwd}
	dirs = append(dirs, a.touches.trees[hsid]...)
	a.mu.Unlock()

	local, err := loadSettings(a.cfg.Paths.Config)
	a.noteConfigProblem(err)
	var trees []checkout
	for _, dir := range dirs {
		top, repo := a.repos.workTree(ctx, local.Repository, existingDir(dir))
		if repo != "" && !slices.ContainsFunc(trees, func(c checkout) bool { return c.top == top }) {
			trees = append(trees, checkout{top, repo})
		}
	}
	out := api.HelperScopesResponse{Scopes: make([]api.CheckedScope, len(req.Scopes))}
	for i, sc := range req.Scopes {
		out.Scopes[i] = checkScope(ctx, trees, cwd, sc, req.New)
	}
	return out, nil
}

// checkScope checks one scope against the checkouts of its repository, the
// first of which the session works in.
func checkScope(ctx context.Context, trees []checkout, cwd string, sc api.Scope, create bool) api.CheckedScope {
	out := api.CheckedScope{Scope: sc}
	if sc.Kind == api.ScopePath && (sc.Key == "~" || strings.HasPrefix(sc.Key, "~/")) {
		out.Problem = "a path is relative to its repository"
		return out
	}
	if !sc.Kind.InRepo() {
		return out
	}
	var tops []string
	for _, c := range trees {
		if strings.EqualFold(c.repo, sc.Repo) {
			// spelled as the Git remote has it
			out.Scope.Repo, out.CheckedOut = c.repo, true
			tops = append(tops, c.top)
		}
	}
	if !out.CheckedOut {
		return out
	}
	switch sc.Kind {
	case api.ScopeBranch:
		var names []string
		for _, top := range tops {
			names = append(names, strings.Fields(git(ctx, top, "for-each-ref", "--format=%(refname:lstrip=2)", "refs/heads/"))...)
			names = append(names, branchIn(ctx, top))
		}
		if out.Local = slices.Contains(names, sc.Key); !out.Local {
			out.Closest = api.Closest(sc.Key, names)
		}
	case api.ScopePath:
		checkPath(ctx, tops, cwd, create, &out)
	}
	return out
}

var errOutside = errors.New("the path leaves the repository through a symbolic link")

// checkPath reads a path from the repository's root or, when only that names
// something, from the session's current directory.
func checkPath(ctx context.Context, tops []string, cwd string, create bool, out *api.CheckedScope) {
	written := out.Scope.Key
	// a path is found in the working tree, or in HEAD when deleted there
	find := func(top, rel string) (spelled string, depth int, found bool, err error) {
		spelled, depth, found, err = spellPath(top, rel)
		if err == nil && !found && git(ctx, top, "cat-file", "-t", "HEAD:"+spelled) != "" {
			found = true
		}
		return spelled, depth, found, err
	}
	var (
		below     string // the current directory below the first tree
		made      string // where a new file of this name would be
		madeDepth = -1
	)
	for i, top := range tops {
		bases := []string{""}
		if i == 0 {
			if real, err := filepath.EvalSymlinks(cwd); err == nil {
				if rel := relativePaths(top, []string{real}); len(rel) > 0 && rel[0] != "." {
					below = rel[0]
					bases = append(bases, below)
				}
			}
		}
		var hits []string
		for _, base := range bases {
			spelled, depth, found, err := find(top, path.Join(base, written))
			switch {
			case errors.Is(err, errOutside):
				out.Problem = err.Error()
				return
			case err != nil:
			case found:
				hits = append(hits, spelled)
			default:
				// a new file goes where most of the directories it names
				// are; the root comes first
				if base != "" {
					depth -= strings.Count(base, "/") + 1
				}
				if depth > madeDepth {
					made, madeDepth = spelled, depth
				}
			}
		}
		if len(hits) > 0 {
			out.Scope.Key = hits[0]
			switch {
			case len(hits) > 1 && hits[1] != hits[0]:
				out.Note = "read " + written + " from the repository's root; " + hits[1] + " exists too"
			case hits[0] != written:
				out.Note = "read " + written + " as " + hits[0]
			}
			return
		}
	}
	if create && made != "" {
		out.Scope.Key = made
		if made != written {
			out.Note = "read " + written + " as " + made
		}
		return
	}
	out.Missing = true
	if out.Closest = closestPath(ctx, tops[0], written); out.Closest == "" && below != "" {
		out.Closest = closestPath(ctx, tops[0], path.Join(below, written))
	}
}

// entryName returns the name the directory has for seg, "" if it has none. A
// file system may match names without regard to case or Unicode form.
func entryName(dir, seg string) string {
	want, err := os.Lstat(filepath.Join(dir, seg))
	if err != nil {
		return ""
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return seg
	}
	if slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == seg }) {
		return seg
	}
	for _, e := range entries {
		if got, err := os.Lstat(filepath.Join(dir, e.Name())); err == nil && os.SameFile(want, got) {
			return e.Name()
		}
	}
	return seg
}

// spellPath follows rel below the top of a working tree and returns it as
// the file system spells it, with linked directories resolved as a touch
// records them. depth counts the leading names that exist; what follows them
// stays as written. A link out of the tree is an error.
func spellPath(top, rel string) (spelled string, depth int, found bool, err error) {
	if top, err = filepath.EvalSymlinks(top); err != nil {
		return rel, 0, false, err
	}
	segs := strings.Split(rel, "/")
	done := "" // the existing part, below top
	for i, seg := range segs {
		dir := filepath.Join(top, done)
		name := entryName(dir, seg)
		if name == "" {
			return path.Join(done, path.Join(segs[i:]...)), i, false, nil
		}
		full := filepath.Join(dir, name)
		real, err := filepath.EvalSymlinks(full)
		if err != nil {
			// a link to nothing is judged by where it points
			target, lerr := os.Readlink(full)
			if lerr != nil || i < len(segs)-1 {
				return path.Join(done, path.Join(segs[i:]...)), i, false, nil
			}
			if real = target; !filepath.IsAbs(target) {
				real = filepath.Join(dir, target)
			}
		}
		in := relativePaths(top, []string{real})
		if len(in) == 0 {
			return rel, i, false, errOutside
		}
		info, err := os.Stat(full)
		switch {
		case err == nil && info.IsDir():
			done = strings.TrimPrefix(in[0], ".")
		case i < len(segs)-1:
			return path.Join(done, path.Join(segs[i:]...)), i, false, nil
		default:
			done = path.Join(done, name)
		}
	}
	return done, len(segs), true, nil
}

// globEscape takes the meaning from the characters of a Git glob.
var globEscape = strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`)

// closestPath suggests what a path that names nothing may misspell: a name
// near the first one that is missing, else a tracked file of its last name
// elsewhere.
func closestPath(ctx context.Context, top, rel string) string {
	spelled, depth, _, err := spellPath(top, rel)
	if err != nil {
		return ""
	}
	segs := strings.Split(spelled, "/")
	if depth < len(segs) {
		parent := path.Join(segs[:depth]...)
		entries, _ := os.ReadDir(filepath.Join(top, parent))
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		if near := api.Closest(segs[depth], names); near != "" {
			whole := path.Join(parent, near, path.Join(segs[depth+1:]...))
			if _, _, found, err := spellPath(top, whole); found && err == nil {
				return whole
			}
			return path.Join(parent, near)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	list := git(ctx, top, "ls-files", "-z", "--", ":(top,icase,glob)**/"+globEscape.Replace(segs[len(segs)-1]))
	first, _, _ := strings.Cut(list, "\x00")
	return first
}
