package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client"
)

// defaultMaxLength caps an attribute's value when its declaration sets no
// max_length.
const defaultMaxLength = 200

// defaultRecentTurns is how many turns recent_paths looks back by default.
const defaultRecentTurns = 3

// slowRefresh is how long the value of a source that runs a command
// (command, change_request) is reused before it runs again.
const slowRefresh = 5 * time.Minute

// sessionConfig is the effective configuration of a workstation's
// sessions: the server's, overridden by the workstation's own.
type sessionConfig struct {
	attributes     []localAttribute
	repositoryRoom bool
	generalRoom    bool
	rules          []api.RoomRule
	repository     repositorySettings
	forge          string
}

// defaultAttributes apply when neither the workstation nor the server
// declares attributes. A ticket is an organization's convention, so it is
// not among them.
var defaultAttributes = []localAttribute{
	{AttributeSpec: api.AttributeSpec{Name: "branch", Label: "Branch"}, Source: localSource{AttributeSource: api.AttributeSource{Type: api.SourceGitBranch}}},
	{AttributeSpec: api.AttributeSpec{Name: "workstation", Label: "Workstation"}, Source: localSource{AttributeSource: api.AttributeSource{Type: api.SourceWorkstation}}},
}

// acceptServerConfig checks the configuration the server publishes. It
// must declare built-in derivations only: the server can never make the
// helper run a command or read an environment variable or file.
func acceptServerConfig(c api.SessionConfig) error {
	return c.Validate()
}

// mergeConfig combines the workstation's settings with the server's
// configuration. Attributes: the server's in its order, where the
// workstation's declaration of the same name replaces it in place, then
// the workstation's others in its order; disabled ones are dropped. When
// neither declares attributes, defaultAttributes apply. Room switches: the
// workstation's, else the server's, else on. Room rules: the workstation's
// when it sets any (even none), else the server's.
func mergeConfig(local settings, server api.SessionConfig) sessionConfig {
	c := sessionConfig{repository: local.Repository, forge: local.Forge}
	switch {
	case local.Attributes == nil && server.Attributes == nil:
		c.attributes = defaultAttributes
	default:
		var merged []localAttribute
		index := map[string]int{}
		for _, a := range server.Attributes {
			index[a.Name] = len(merged)
			merged = append(merged, localAttribute{AttributeSpec: a, Source: localSource{AttributeSource: a.Source}})
		}
		for _, a := range local.Attributes {
			if i, ok := index[a.Name]; ok {
				merged[i] = a
				continue
			}
			merged = append(merged, a)
		}
		for _, a := range merged {
			if !a.Disabled {
				c.attributes = append(c.attributes, a)
			}
		}
	}
	pick := func(local, server *bool) bool {
		switch {
		case local != nil:
			return *local
		case server != nil:
			return *server
		}
		return true
	}
	c.repositoryRoom = pick(local.Rooms.Repository, server.Rooms.Repository)
	c.generalRoom = pick(local.Rooms.General, server.Rooms.General)
	c.rules = server.Rooms.Rules
	if local.Rooms.Rules != nil {
		c.rules = local.Rooms.Rules
	}
	return c
}

// autoJoin proposes the rooms a session joins: the room of the repository
// it works in, those of the room rules whose attribute has a value,
// general, and the rooms of the other repositories its turns touched. The
// server decides which it joins; the room limit refuses the last first.
func (c sessionConfig) autoJoin(repo string, attrs []api.Attribute, touched []string) []api.RoomRef {
	var out []api.RoomRef
	if c.repositoryRoom && repo != "" {
		out = append(out, api.RoomRef{Kind: api.RoomRepo, Key: repo})
	}
	for _, r := range c.rules {
		if v := api.AttributeValue(attrs, r.Attribute); v != "" {
			out = append(out, api.RoomRef{Kind: r.Kind, Key: v})
		}
	}
	if c.generalRoom {
		out = append(out, api.RoomRef{Kind: api.RoomGeneral})
	}
	for _, t := range touched {
		if c.repositoryRoom && t != repo {
			out = append(out, api.RoomRef{Kind: api.RoomRepo, Key: t})
		}
	}
	return out
}

// sourceInput is what the sources of one session read.
type sourceInput struct {
	Cwd         string
	Branch      string
	Workstation string
	// Private sessions compute no transcript-derived attributes.
	Private bool
	// Titles name the session and LastPrompt is the first line of its
	// latest prompt, all redacted.
	Titles     sessionTitles
	LastPrompt string
	// TurnPaths are the files edited per turn, newest turn first.
	TurnPaths [][]string
	Getenv    func(string) string
}

// sessionTitles are the names a session has, in the order working_on
// prefers them.
type sessionTitles struct {
	// Custom is the title the person gave the session (/rename).
	Custom string
	// Agent is what the session's agent says it works on (barcamp_working_on).
	Agent string
	// Generated is the title the harness generated.
	Generated string
}

// first returns the first title set.
func (t sessionTitles) first() string {
	for _, v := range []string{t.Custom, t.Agent, t.Generated} {
		if v != "" {
			return v
		}
	}
	return ""
}

// transcriptFacts picks what transcript-derived attributes may show of a
// session's turns, oldest first. Every session in the session's rooms sees
// these values, so nothing comes from a turn that is held (by the person or
// for review after the server's scan), a prompt only from a turn the server
// took, and the harness's and the person's titles, which repeat what the
// prompts said, only while no turn is held and one was taken. What the
// agent set needs no upload but is hidden while a turn is held, and gives
// way to the person's title even while that is hidden.
func transcriptFacts(titles sessionTitles, turns []*memTurn) (sessionTitles, string, [][]string) {
	if titles.Custom != "" {
		titles.Agent = ""
	}
	var lastPrompt string
	var paths [][]string
	held, uploaded := false, false
	for i := len(turns) - 1; i >= 0; i-- {
		t := turns[i]
		if t.State == api.TurnHeld || t.State == api.TurnQuarantined {
			held = true
			continue
		}
		if t.State == api.TurnUploaded {
			uploaded = true
			if lastPrompt == "" {
				lastPrompt = t.Preview
			}
		}
		paths = append(paths, t.Paths)
	}
	if held || !uploaded {
		titles.Custom, titles.Generated = "", ""
	}
	if held {
		titles.Agent = ""
	}
	return titles, lastPrompt, paths
}

// slowCache keeps the values of sources that run commands, per attribute.
type slowCache struct {
	mu     sync.Mutex
	values map[string]slowValue
	at     func() time.Time
}

type slowValue struct {
	value string
	at    time.Time
}

func newSlowCache() *slowCache {
	return &slowCache{values: map[string]slowValue{}, at: time.Now}
}

// get returns the cached value of key, or computes and keeps it.
func (c *slowCache) get(key string, compute func() string) string {
	c.mu.Lock()
	v, ok := c.values[key]
	now := c.at()
	c.mu.Unlock()
	if ok && now.Sub(v.at) < slowRefresh {
		return v.value
	}
	value := compute()
	c.mu.Lock()
	c.values[key] = slowValue{value: value, at: now}
	c.mu.Unlock()
	return value
}

// evaluateAttributes computes the session's attributes in configured
// order, each capped to its maximum length; attributes without a value
// are left out.
func evaluateAttributes(ctx context.Context, c sessionConfig, in sourceInput, cache *slowCache) []api.Attribute {
	out := []api.Attribute{}
	for _, a := range c.attributes {
		transcript := api.TranscriptSource(a.Source.Type)
		if transcript && in.Private {
			continue
		}
		value := api.OneLine(sourceValue(ctx, c, a, in, cache))
		if a.Source.Type == api.SourceWorkingOn {
			value = api.ShortenWorkingOn(value)
		}
		if value == "" {
			continue
		}
		limit := a.MaxLength
		if limit <= 0 {
			limit = defaultMaxLength
		}
		label := a.Label
		if label == "" {
			label = a.Name
		}
		visibility := a.Visibility
		if visibility == "" {
			visibility = api.VisibleToReaders
		}
		out = append(out, api.Attribute{Name: a.Name, Label: label, Value: api.Cap(value, limit), Visibility: visibility, Transcript: transcript})
	}
	return out
}

// longNameNotice tells the person that others see only a part of the name
// they gave the session, "" when it fits. Claude Code's mod refuses a too
// long /rename; this covers every other way to name a session.
func longNameNotice(name string) string {
	n := utf8.RuneCountInString(name)
	if n <= api.MaxWorkingOn {
		return ""
	}
	return fmt.Sprintf("Agent Barcamp: this session's name is %d characters; other sessions see at most %d of it, %q. "+
		"/rename it to a short noun phrase to choose the words yourself.", n, api.MaxWorkingOn, api.ShortenWorkingOn(name))
}

// slugTitle matches what names a session before anything says what it
// works on: a word slug such as weathering-fox, or the start of an id.
var slugTitle = regexp.MustCompile(`^(?:[a-z]+(?:-[a-z]+){1,2}|[0-9a-f]{8})$`)

// nudgeInput is what decides whether the prompt hook reminds the agent to
// say what its session works on.
type nudgeInput struct {
	// Shown says whether an attribute shows what the session works on.
	Shown   bool
	Private bool
	// Custom, Agent and Title are the person's, the agent's and the
	// harness's generated title; AgentBranch the branch when the agent set
	// its own, Branch the branch now.
	Custom, Agent, Title string
	Branch, AgentBranch  string
	// Nudged is the condition the agent was last reminded of.
	Nudged string
}

// workingOnNudge returns the condition that is due a reminder and its one
// line for the agent, or "" twice: when the session has no name of its own
// but a placeholder (unnamed), or when the branch changed since the agent
// set what it works on (branch:<branch>). A condition is reminded of once,
// never where nothing shows the text, for a private session, or against
// the person's own title.
func workingOnNudge(in nudgeInput) (key, text string) {
	if !in.Shown || in.Private || in.Custom != "" {
		return "", ""
	}
	switch {
	case in.Agent == "" && (in.Title == "" || slugTitle.MatchString(in.Title)):
		key = "unnamed"
		text = "Agent Barcamp: other sessions know this one by what it works on. Say so in 2 to 6 words with barcamp_working_on."
	case in.Agent != "" && in.Branch != in.AgentBranch:
		key = "branch:" + in.Branch
		text = "Agent Barcamp: the branch is now " + api.Cap(api.OneLine(in.Branch), 100) +
			". If your task changed, update what this session works on with barcamp_working_on."
	}
	if key == in.Nudged {
		return "", ""
	}
	return key, text
}

func sourceValue(ctx context.Context, c sessionConfig, a localAttribute, in sourceInput, cache *slowCache) string {
	s := a.Source
	switch s.Type {
	case api.SourceGitBranch:
		return in.Branch
	case api.SourceBranchRegex:
		return branchMatch(s.Pattern, in.Branch)
	case api.SourceWorkstation:
		return in.Workstation
	case api.SourceWorkingOn:
		if title := in.Titles.first(); title != "" {
			return title
		}
		return in.LastPrompt
	case api.SourceRecentPaths:
		return recentPaths(in.TurnPaths, s.Turns)
	case api.SourceChangeRequest:
		if c.forge == "" || in.Branch == "" {
			return ""
		}
		return cache.get(a.Name+"\x00"+in.Branch, func() string { return changeRequest(ctx, c.forge, in.Cwd) })
	case sourceEnv:
		if s.Var == "" || in.Getenv == nil {
			return ""
		}
		return in.Getenv(s.Var)
	case sourceGitConfig:
		if s.Key == "" || in.Cwd == "" {
			return ""
		}
		ctx, cancel := context.WithTimeout(ctx, gitTimeout)
		defer cancel()
		return git(ctx, in.Cwd, "config", "--get", s.Key)
	case sourceCommand:
		if len(s.Command) == 0 {
			return ""
		}
		return cache.get(a.Name, func() string {
			out, _ := runCommand(ctx, in.Cwd, s.timeout(), s.Command)
			return out
		})
	}
	return ""
}

// branchMatch returns the first match of pattern in branch, or its first
// capture group when the pattern has one.
func branchMatch(pattern, branch string) string {
	if branch == "" {
		return ""
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return ""
	}
	m := re.FindStringSubmatch(branch)
	switch {
	case m == nil:
		return ""
	case len(m) > 1:
		return m[1]
	}
	return m[0]
}

// recentPaths lists the files of the newest turns, newest first, each once.
func recentPaths(turns [][]string, n int) string {
	if n <= 0 {
		n = defaultRecentTurns
	}
	var out []string
	seen := map[string]bool{}
	for i, paths := range turns {
		if i == n {
			break
		}
		for _, p := range paths {
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return strings.Join(out, ", ")
}

// runCommand runs argv in dir with a timeout and returns the first
// maxCommandOutput bytes of its standard output; the error output is
// discarded.
func runCommand(ctx context.Context, dir string, timeout time.Duration, argv []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.WaitDelay = time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	out, _ := io.ReadAll(io.LimitReader(stdout, maxCommandOutput))
	_, _ = io.Copy(io.Discard, stdout)
	if err := cmd.Wait(); err != nil {
		return "", err
	}
	return string(out), nil
}

// changeRequest returns the URL of the open pull or merge request of the
// branch checked out in dir, asking the forge's command-line tool.
func changeRequest(ctx context.Context, forge, dir string) string {
	argv := []string{"gh", "pr", "view", "--json", "url,state"}
	if forge == forgeGitLab {
		argv = []string{"glab", "mr", "view", "--output", "json"}
	}
	out, err := runCommand(ctx, dir, 5*time.Second, argv)
	if err != nil {
		return ""
	}
	var cr struct {
		URL    string `json:"url"`
		WebURL string `json:"web_url"`
		State  string `json:"state"`
	}
	if json.Unmarshal([]byte(out), &cr) != nil {
		return ""
	}
	switch strings.ToLower(cr.State) {
	case "open", "opened":
	default:
		return ""
	}
	if cr.URL != "" {
		return cr.URL
	}
	return cr.WebURL
}

// relativePaths turns edited files into paths relative to the session's
// directory; files outside it are left out, so that no local path leaves
// the workstation.
func relativePaths(cwd string, paths []string) []string {
	var out []string
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		rel, err := filepath.Rel(cwd, p)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		out = append(out, filepath.ToSlash(rel))
	}
	return out
}

// hostname is the workstation attribute's fallback before enrolment.
func hostname() string {
	h, _ := os.Hostname()
	return h
}

// orgRefresh is how often the helper fetches the server's session
// configuration.
const orgRefresh = 5 * time.Minute

// effectiveConfig returns the effective session configuration: the
// workstation's settings over the configuration the server publishes.
func (a *Agent) effectiveConfig(ctx context.Context, c *client.Client) sessionConfig {
	local, err := loadSettings(a.cfg.Paths.Config)
	a.noteConfigProblem(err)
	return mergeConfig(local, a.serverConfig(ctx, c))
}

// noteConfigProblem logs a configuration problem once, not at every
// heartbeat.
func (a *Agent) noteConfigProblem(err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	a.mu.Lock()
	changed := msg != a.configErr
	a.configErr = msg
	a.mu.Unlock()
	if changed && msg != "" {
		a.log.Printf("session configuration: %s", msg)
	}
}

// serverConfig returns the server's session configuration, fetched again
// once it is orgRefresh old. A server without one (before 0.5.0) answers
// 404, which counts as none; a configuration that is not acceptable is
// ignored as a whole.
func (a *Agent) serverConfig(ctx context.Context, c *client.Client) api.SessionConfig {
	a.mu.Lock()
	cfg, at := a.org, a.orgAt
	a.mu.Unlock()
	if c == nil || time.Since(at) < orgRefresh {
		return cfg
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	got, err := c.SessionConfig(rctx)
	switch {
	case client.StatusOf(err) == http.StatusNotFound:
		got = api.SessionConfig{}
	case err != nil:
		a.log.Printf("fetching the server's session configuration: %v", err)
		return cfg
	}
	if err := acceptServerConfig(got); err != nil {
		a.log.Printf("ignoring the server's session configuration: %v", err)
		got = api.SessionConfig{}
	}
	a.mu.Lock()
	a.org, a.orgAt = got, time.Now()
	a.mu.Unlock()
	return got
}

// describe computes what the helper tells the server about a session: its
// repository, its attributes, the rooms it proposes to join and what the
// attributes show it works on (standingScopes), nothing for a private one.
func (a *Agent) describe(ctx context.Context, c *client.Client, hsid, cwd string) (string, []api.Attribute, []api.RoomRef, []api.Scope) {
	cfg := a.effectiveConfig(ctx, c)
	work := resolveWork(ctx, cwd, cfg.repository)
	in := sourceInput{Cwd: cwd, Branch: work.Branch, Workstation: hostname(), Getenv: os.Getenv}
	a.mu.Lock()
	if a.cred != nil && a.cred.Name != "" {
		in.Workstation = a.cred.Name
	}
	var touched []string
	if s, ok := a.st.Sessions[hsid]; ok {
		in.Private = s.Private
		touched = slices.Clone(s.Touched)
		if !s.Private {
			in.Titles.Agent = s.WorkingOn
		}
	}
	if ms, ok := a.mem.sessions[hsid]; ok && !in.Private {
		in.Titles.Custom, in.Titles.Generated = ms.Cursor.CustomTitle, ms.Cursor.Title
		in.Titles, in.LastPrompt, in.TurnPaths = transcriptFacts(in.Titles, ms.Turns)
	}
	cache, ok := a.slow[hsid]
	if !ok {
		cache = newSlowCache()
		a.slow[hsid] = cache
	}
	redactor := a.mem.redactor
	a.mu.Unlock()
	if redactor != nil {
		// before they are shortened: a cut secret would pass the redactor
		t := &in.Titles
		redacted, _ := redactor.Redact([]string{t.Custom, t.Agent, t.Generated})
		t.Custom, t.Agent, t.Generated = redacted[0], redacted[1], redacted[2]
	}
	attrs := evaluateAttributes(ctx, cfg, in, cache)
	// never nil: an empty list ends what was reported before
	standing := []api.Scope{}
	if !in.Private {
		local, _ := loadSettings(a.cfg.Paths.Config)
		branch := work.Branch
		if isDefaultBranch(ctx, cwd, branch) {
			branch = ""
		}
		standing = append(standing, a.standingScopes(cfg, a.switchedOff(local), work.Repo, branch, attrs)...)
	}
	if redactor == nil {
		// without the redactor nothing derived from the transcript leaves
		attrs = api.WithoutTranscript(attrs)
	} else if len(attrs) > 0 {
		values := make([]string, len(attrs))
		for i, at := range attrs {
			values[i] = at.Value
		}
		redacted, _ := redactor.Redact(values)
		for i := range attrs {
			attrs[i].Value = redacted[i]
		}
	}
	return work.Repo, attrs, cfg.autoJoin(work.Repo, attrs, touched), standing
}
