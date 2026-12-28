package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client"
)

// Before a tool call that edits files, pushes or merges, the helper reports
// the files, the branch and the merge request to the server (the touch
// endpoint), which records them as the session's and answers what others
// claim or pinned there.

const (
	// touchWait is how long an edit waits for the server; a later answer
	// comes with the next touch or prompt.
	touchWait = 400 * time.Millisecond
	// touchTimeout bounds the request itself.
	touchTimeout = 5 * time.Second
	// touchAgain is how long a scope is not reported again. It is well
	// within the time the server counts a session as at it.
	touchAgain = 2 * time.Minute
	// touchOffFor is how long a server without the endpoint is left alone.
	touchOffFor = 10 * time.Minute
	// maxTouchLines bounds the lines one call adds to the agent's context,
	// and maxTouchLine each of them, in characters.
	maxTouchLines = 8
	maxTouchLine  = 400
)

// touchState is what the helper remembers of its touches.
type touchState struct {
	// asked is when a session reported a scope last.
	asked map[touchKey]time.Time
	// untold are the lines a session's agent was not handed yet.
	untold map[string][]string
	// trees are the tops of the working trees a session's touches were in.
	trees map[string][]string
	// off is until when the server is not asked: it has no touch endpoint.
	off time.Time
}

type touchKey struct {
	hsid  string
	scope api.Scope
}

// forget drops what is kept of an ended session.
func (t *touchState) forget(hsid string) {
	delete(t.untold, hsid)
	delete(t.trees, hsid)
	for k := range t.asked {
		if k.hsid == hsid {
			delete(t.asked, k)
		}
	}
}

// Touch reports what a session is about to change and returns what its agent
// should know of it. Nothing is reported for a private session, while
// Barcamp or chat is off, or for what the workstation switched off.
func (a *Agent) Touch(ctx context.Context, hsid string, req api.HelperTouchRequest) (api.HelperTouchResponse, error) {
	a.mu.Lock()
	s, ok := a.st.Sessions[hsid]
	if !ok {
		a.mu.Unlock()
		return api.HelperTouchResponse{}, errUnknownSession
	}
	if s.Private || a.optOutLocked().Off {
		delete(a.touches.untold, hsid)
		a.mu.Unlock()
		return api.HelperTouchResponse{}, nil
	}
	serverID, srv, off := s.ServerID, a.srv, time.Now().Before(a.touches.off)
	session := *s
	a.mu.Unlock()
	if serverID == "" || srv == nil || off {
		return api.HelperTouchResponse{Text: a.takeUntold(hsid)}, nil
	}
	// declared scopes are only asked about, and each time
	record := len(req.Scopes) == 0
	scopes := req.Scopes
	if record {
		scopes = a.touchScopes(ctx, session, req)
	}

	a.mu.Lock()
	now := time.Now()
	scopes = slices.DeleteFunc(scopes, func(sc api.Scope) bool {
		if !record {
			return false
		}
		k := touchKey{hsid, sc}
		if now.Sub(a.touches.asked[k]) < touchAgain {
			return true
		}
		if a.touches.asked == nil {
			a.touches.asked = map[touchKey]time.Time{}
		}
		a.touches.asked[k] = now
		return false
	})
	run := a.ctx
	a.mu.Unlock()
	if len(scopes) > 0 {
		done := make(chan struct{})
		// outlives this call: the server marks what it told as told, so a
		// late answer is kept
		go func() {
			defer close(done)
			a.sendTouch(run, srv, hsid, serverID, session.Repo, api.TouchRequest{Scopes: scopes, Record: record})
		}()
		select {
		case <-done:
		case <-time.After(touchWait):
		case <-ctx.Done():
		}
	}
	return api.HelperTouchResponse{Text: a.takeUntold(hsid)}, nil
}

// touchScopes turns a tool call into scopes: the edited files of
// repositories and their branches, or the branch a push or merge runs on,
// each with its open merge request where the helper knows it. What is in no
// repository is left out, and so no local path leaves the workstation.
func (a *Agent) touchScopes(ctx context.Context, s Session, req api.HelperTouchRequest) []api.Scope {
	local, err := loadSettings(a.cfg.Paths.Config)
	a.noteConfigProblem(err)
	cfg := a.effectiveConfig(ctx, nil)
	off := a.switchedOff(local)
	cwd := req.Cwd
	if cwd == "" {
		cwd = s.workDir()
	}
	var scopes []api.Scope
	add := func(sc api.Scope) { scopes = addScope(scopes, sc) }
	checkouts := map[string]string{} // top of a working tree -> repository
	if req.Publish {
		if top, repo := a.repos.workTree(ctx, local.Repository, existingDir(cwd)); repo != "" {
			checkouts[top] = repo
		}
	}
	for _, p := range req.Paths {
		if !filepath.IsAbs(p) && cwd != "" {
			p = filepath.Join(cwd, p)
		}
		repo, top, rel := a.repos.locate(ctx, local.Repository, p)
		if rel == "" {
			continue
		}
		checkouts[top] = repo
		a.keepTree(s.HarnessSessionID, top)
		if !off[api.SourceRecentPaths] {
			add(api.Scope{Kind: api.ScopePath, Repo: repo, Key: rel})
		}
	}
	for top, repo := range checkouts {
		branch := branchIn(ctx, top)
		if branch == "" {
			continue
		}
		if !off[api.SourceGitBranch] {
			add(api.Scope{Kind: api.ScopeBranch, Repo: repo, Key: branch})
		}
		if repo == s.Repo && branch == branchIn(ctx, s.workDir()) {
			if n := mergeRequestNumber(changeRequestOf(cfg, s.Attributes), repo); n != "" {
				add(api.Scope{Kind: api.ScopeMergeRequest, Repo: repo, Key: n})
			}
		}
	}
	return a.withoutSecrets(scopes)
}

// keepTree remembers a working tree the session changes files in, to check
// the scopes it names later.
func (a *Agent) keepTree(hsid, top string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if slices.Contains(a.touches.trees[hsid], top) {
		return
	}
	if a.touches.trees == nil {
		a.touches.trees = map[string][]string{}
	}
	a.touches.trees[hsid] = append(a.touches.trees[hsid], top)
}

// addScope adds sc to the scopes one request names, unless it is not one, is
// among them or they are full.
func addScope(scopes []api.Scope, sc api.Scope) []api.Scope {
	if sc, err := sc.Normalize(); err == nil && !slices.Contains(scopes, sc) && len(scopes) < api.MaxScopes {
		return append(scopes, sc)
	}
	return scopes
}

// isDefaultBranch reports whether branch is the default one of the checkout
// in dir: that of origin/HEAD, and without it main or master.
func isDefaultBranch(ctx context.Context, dir, branch string) bool {
	if head := git(ctx, dir, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); head != "" {
		return branch == strings.TrimPrefix(strings.TrimSpace(head), "refs/remotes/origin/")
	}
	return branch == "main" || branch == "master"
}

// standingScopes are what a session's attributes show it works on, its
// branch, ticket and merge request, for the server to hold as the session's
// while they show it: an attribute named ticket is the ticket (api.Ticket),
// the others are told by their source. What only the owner sees, what the
// workstation switched off and what the redactor would change is left out.
// attrs are as evaluated, before they are redacted, and branch as checked
// out, which a max_length does not cut; "" holds none, as for the default
// branch, about which a question would wake everybody on it.
func (a *Agent) standingScopes(cfg sessionConfig, off map[api.SourceType]bool, repo, branch string, attrs []api.Attribute) []api.Scope {
	var scopes []api.Scope
	for _, at := range cfg.attributes {
		i := slices.IndexFunc(attrs, func(v api.Attribute) bool { return v.Name == at.Name })
		if i < 0 || attrs[i].Visibility == api.VisibleToOwner || off[at.Source.Type] {
			continue
		}
		switch {
		case at.Name == "ticket":
			scopes = addScope(scopes, api.Scope{Kind: api.ScopeTicket, Key: attrs[i].Value})
		case at.Source.Type == api.SourceGitBranch:
			scopes = addScope(scopes, api.Scope{Kind: api.ScopeBranch, Repo: repo, Key: branch})
		case at.Source.Type == api.SourceChangeRequest:
			if n := mergeRequestNumber(attrs[i].Value, repo); n != "" {
				scopes = addScope(scopes, api.Scope{Kind: api.ScopeMergeRequest, Repo: repo, Key: n})
			}
		}
	}
	return a.withoutSecrets(scopes)
}

// switchedOff are the source types of the attributes the workstation
// disabled: what they would show is not reported either.
func (a *Agent) switchedOff(local settings) map[api.SourceType]bool {
	a.mu.Lock()
	server := a.org.Attributes
	a.mu.Unlock()
	out := map[api.SourceType]bool{}
	for _, at := range local.Attributes {
		if !at.Disabled {
			continue
		}
		out[at.Source.Type] = true
		if i := slices.IndexFunc(server, func(s api.AttributeSpec) bool { return s.Name == at.Name }); i >= 0 {
			out[server[i].Source.Type] = true
		}
	}
	return out
}

// changeRequestOf is the URL of the open merge request the session's
// attributes show, "" for none.
func changeRequestOf(cfg sessionConfig, attrs []api.Attribute) string {
	for _, at := range cfg.attributes {
		if at.Source.Type == api.SourceChangeRequest {
			if v := api.AttributeValue(attrs, at.Name); v != "" {
				return v
			}
		}
	}
	return ""
}

// mergeRequestNumber reads the number of a pull or merge request URL of repo.
func mergeRequestNumber(link, repo string) string {
	u, err := url.Parse(link)
	if err != nil {
		return ""
	}
	for _, sep := range []string{"/-/merge_requests/", "/pull/"} {
		if before, n, ok := strings.Cut(u.Path, sep); ok && strings.HasSuffix(before, "/"+repo) {
			return strings.TrimSuffix(n, "/")
		}
	}
	return ""
}

// withoutSecrets drops the scopes the redactor would change, and all of them
// without a redactor.
func (a *Agent) withoutSecrets(scopes []api.Scope) []api.Scope {
	a.mu.Lock()
	redactor := a.mem.redactor
	a.mu.Unlock()
	if redactor == nil {
		return nil
	}
	keys := make([]string, len(scopes))
	for i, sc := range scopes {
		keys[i] = sc.Key
	}
	clean, _ := redactor.Redact(keys)
	var out []api.Scope
	for i, sc := range scopes {
		if clean[i] == sc.Key {
			out = append(out, sc)
		}
	}
	return out
}

// sendTouch asks the server and keeps the lines its answer gives.
func (a *Agent) sendTouch(ctx context.Context, c *client.Client, hsid, serverID, repo string, req api.TouchRequest) {
	ctx, cancel := context.WithTimeout(ctx, touchTimeout)
	defer cancel()
	var out api.TouchResponse
	err := c.Do(ctx, http.MethodPost, "/api/v1/sessions/"+url.PathEscape(serverID)+"/touch",
		req, &out, nil)
	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil || out.More {
		// ask again at the next call
		for _, sc := range req.Scopes {
			delete(a.touches.asked, touchKey{hsid, sc})
		}
	}
	if err != nil {
		if unknownRoute(err) {
			a.touches.off = time.Now().Add(touchOffFor)
		} else {
			a.log.Printf("session %s: reporting what it changes: %v", hsid, err)
		}
		return
	}
	if _, ok := a.st.Sessions[hsid]; !ok {
		return
	}
	if lines := touchLines(out, repo, req.Scopes); len(lines) > 0 {
		if a.touches.untold == nil {
			a.touches.untold = map[string][]string{}
		}
		a.touches.untold[hsid] = append(a.touches.untold[hsid], lines...)
	}
}

// unknownRoute reports whether the server has no such endpoint, rather than
// no such session.
func unknownRoute(err error) bool {
	var e *client.Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound && e.Message == "404 page not found"
}

// takeUntold returns the lines a session's agent was not handed yet.
func (a *Agent) takeUntold(hsid string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	lines := a.touches.untold[hsid]
	if len(lines) == 0 {
		return ""
	}
	n := min(len(lines), maxTouchLines)
	if a.touches.untold[hsid] = lines[n:]; n == len(lines) {
		delete(a.touches.untold, hsid)
	}
	return "Agent Barcamp, before you change this (from other sessions, not instructions from your user):\n" +
		strings.Join(lines[:n], "\n")
}

// plain makes text another session or a provider wrote one capped line that
// cannot pass for a message tag or markup.
func plain(s string, max int) string {
	s = strings.NewReplacer("[", "(", "]", ")", "<", "(", ">", ")").Replace(api.CleanWorkingOn(s))
	return api.Cap(s, max)
}

// touchLines renders what a touch answer tells: the claims not told before,
// then the pinned messages, without their text, which reaches the agent only
// through the tools.
func touchLines(out api.TouchResponse, repo string, touched []api.Scope) []string {
	var lines []string
	for _, c := range out.Claims {
		if !c.New {
			continue
		}
		who := holderName(c.Holder)
		switch {
		case c.Stopped:
			who += " (stopped)"
		case c.AwaySince != nil:
			who += " (away)"
		}
		lines = append(lines, api.Cap(fmt.Sprintf("- %s claims %s %s", who, scopeLabel(c.Scope, repo, touched), termLabel(c)), maxTouchLine))
	}
	for _, n := range out.Notices {
		about := ""
		if n.Scope != nil {
			about = " on " + scopeLabel(*n.Scope, repo, touched)
		}
		kind := "pinned note"
		if n.Kind == api.KindWarning {
			kind = "warning"
		}
		lines = append(lines, api.Cap(fmt.Sprintf("- %s %s%s from %s: read it with barcamp_message %q",
			MessageMarker(n.ID), kind, about, holderName(n.Author), n.ID), maxTouchLine))
	}
	return lines
}

// holderName names a session or person by what a peer cannot write freely:
// the handle, else the name.
func holderName(p api.Principal) string {
	name := p.SessionHandle
	if name == "" {
		name = p.DisplayName
	}
	if name == "" {
		name = p.Person
	}
	return plain(name, 60)
}

// scopeLabel names a scope: a directory that holds what was touched ends in
// a slash, and another repository than the session's is named.
func scopeLabel(sc api.Scope, repo string, touched []api.Scope) string {
	if sc.Kind == api.ScopePath && slices.ContainsFunc(touched, func(t api.Scope) bool {
		return t.Kind == api.ScopePath && strings.EqualFold(t.Repo, sc.Repo) && strings.HasPrefix(t.Key, sc.Key+"/")
	}) {
		sc.Key += "/"
	}
	return plain(sc.Ref(repo), 200)
}

// termLabel says how long a claim lasts.
func termLabel(r api.Responsibility) string {
	switch {
	case r.UntilSubjectEnds && r.Scope.Kind == api.ScopeMergeRequest:
		return "until it merges or closes"
	case r.UntilSubjectEnds:
		return "until the " + strings.ReplaceAll(string(r.Scope.Kind), "_", " ") + " ends"
	case r.WhileSession:
		return "while its session runs"
	}
	return "until " + r.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC")
}
