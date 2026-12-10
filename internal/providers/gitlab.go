package providers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// GitLabConfig configures the GitLab access provider.
type GitLabConfig struct {
	// BaseURL is the GitLab instance, for example https://gitlab.example.org.
	BaseURL string
	// Token is a read-only token (scope read_api). ReadableRepos also needs
	// the sudo scope on an administrator's token.
	Token string
	// MinAccessLevel is the lowest membership level that may read code;
	// default 20 (Reporter).
	MinAccessLevel int
	// CacheTTL is how long a positive answer is kept; default 5 minutes.
	CacheTTL time.Duration
	// NegativeTTL is how long a negative answer is kept before it is asked
	// again; default 30 seconds.
	NegativeTTL time.Duration
	// HTTPClient defaults to a client with a 10 second timeout.
	HTTPClient *http.Client
}

// GitLab is an AccessProvider that asks GitLab's API v4 for project
// membership, including membership inherited from groups. People are GitLab
// usernames.
type GitLab struct {
	cfg      GitLabConfig
	base     string
	answers  *ttlCache[bool]
	users    *ttlCache[int64]
	projects *ttlCache[gitlabProject]
}

type gitlabProject struct {
	ID         int64  `json:"id"`
	Path       string `json:"path_with_namespace"`
	Visibility string `json:"visibility"`
}

// NewGitLab returns a GitLab access provider.
func NewGitLab(cfg GitLabConfig) (*GitLab, error) {
	if cfg.BaseURL == "" || cfg.Token == "" {
		return nil, errors.New("gitlab: base URL and token are required")
	}
	if cfg.MinAccessLevel == 0 {
		cfg.MinAccessLevel = 20
	}
	if cfg.CacheTTL == 0 {
		cfg.CacheTTL = 5 * time.Minute
	}
	if cfg.NegativeTTL == 0 {
		cfg.NegativeTTL = 30 * time.Second
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &GitLab{
		cfg:      cfg,
		base:     strings.TrimSuffix(cfg.BaseURL, "/") + "/api/v4",
		answers:  newTTLCache[bool](),
		users:    newTTLCache[int64](),
		projects: newTTLCache[gitlabProject](),
	}, nil
}

func (g *GitLab) header() http.Header {
	return http.Header{"Private-Token": {g.cfg.Token}}
}

func (g *GitLab) ttl(positive bool) time.Duration {
	if positive {
		return g.cfg.CacheTTL
	}
	return g.cfg.NegativeTTL
}

// userID returns the GitLab user id of an active user, or 0 if none.
func (g *GitLab) userID(ctx context.Context, username string) (int64, error) {
	if id, ok := g.users.get(username); ok {
		return id, nil
	}
	var users []struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
		State    string `json:"state"`
	}
	if _, err := getJSON(ctx, g.cfg.HTTPClient, g.base+"/users?username="+url.QueryEscape(username), g.header(), &users); err != nil {
		return 0, fmt.Errorf("gitlab: look up user: %w", err)
	}
	var id int64
	for _, u := range users {
		if strings.EqualFold(u.Username, username) && u.State == "active" {
			id = u.ID
		}
	}
	g.users.put(username, id, g.ttl(id != 0))
	return id, nil
}

// project returns the project, or a zero project if GitLab does not know it.
func (g *GitLab) project(ctx context.Context, repo string) (gitlabProject, error) {
	if p, ok := g.projects.get(repo); ok {
		return p, nil
	}
	var p gitlabProject
	_, err := getJSON(ctx, g.cfg.HTTPClient, g.base+"/projects/"+url.PathEscape(repo), g.header(), &p)
	if err != nil && !errors.Is(err, errNotFound) {
		return gitlabProject{}, fmt.Errorf("gitlab: look up project: %w", err)
	}
	g.projects.put(repo, p, g.ttl(p.ID != 0))
	return p, nil
}

// CanRead implements AccessProvider.
func (g *GitLab) CanRead(ctx context.Context, s Subject, repo string) (bool, error) {
	key := s.Person + "\x00" + repo
	if ok, cached := g.answers.get(key); cached {
		return ok, nil
	}
	ok, err := g.canRead(ctx, s.Person, repo)
	if err != nil {
		return false, err
	}
	g.answers.put(key, ok, g.ttl(ok))
	return ok, nil
}

func (g *GitLab) canRead(ctx context.Context, person, repo string) (bool, error) {
	uid, err := g.userID(ctx, person)
	if err != nil || uid == 0 {
		return false, err
	}
	p, err := g.project(ctx, repo)
	if err != nil || p.ID == 0 {
		return false, err
	}
	if p.Visibility == "public" || p.Visibility == "internal" {
		return true, nil
	}
	var member struct {
		AccessLevel int `json:"access_level"`
	}
	_, err = getJSON(ctx, g.cfg.HTTPClient,
		fmt.Sprintf("%s/projects/%d/members/all/%d", g.base, p.ID, uid), g.header(), &member)
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("gitlab: look up membership: %w", err)
	}
	return member.AccessLevel >= g.cfg.MinAccessLevel, nil
}

// RepoExists implements AccessProvider.
func (g *GitLab) RepoExists(ctx context.Context, repo string) (bool, error) {
	p, err := g.project(ctx, repo)
	return p.ID != 0, err
}

// ReadableRepos implements AccessProvider. It lists the projects the person
// is a member of at the minimum access level, impersonating them with the
// Sudo header.
func (g *GitLab) ReadableRepos(ctx context.Context, s Subject) ([]string, error) {
	h := g.header()
	h.Set("Sudo", s.Person)
	var out []string
	page := "1"
	for page != "" {
		var projects []gitlabProject
		u := fmt.Sprintf("%s/projects?simple=true&per_page=100&min_access_level=%d&page=%s",
			g.base, g.cfg.MinAccessLevel, url.QueryEscape(page))
		hdr, err := getJSON(ctx, g.cfg.HTTPClient, u, h, &projects)
		if err != nil {
			return nil, fmt.Errorf("gitlab: list projects: %w", err)
		}
		for _, p := range projects {
			out = append(out, p.Path)
		}
		page = hdr.Get("X-Next-Page")
		if _, err := strconv.Atoi(page); err != nil {
			page = ""
		}
	}
	return out, nil
}
