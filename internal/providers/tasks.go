package providers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// DefaultKeyPattern matches Jira-style keys such as PROJ-123.
const DefaultKeyPattern = `[A-Z][A-Z0-9]+-[0-9]+`

// Pattern is a TaskProvider that only checks the key pattern. Every key
// that matches exists; no ticket is ever done.
type Pattern struct {
	re *regexp.Regexp
}

// NewPattern returns a pattern task provider.
func NewPattern(pattern string) (*Pattern, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("task key pattern: %w", err)
	}
	return &Pattern{re: re}, nil
}

// KeyPattern implements TaskProvider.
func (p *Pattern) KeyPattern() *regexp.Regexp { return p.re }

// Lookup implements TaskProvider.
func (p *Pattern) Lookup(_ context.Context, key string) (Task, error) {
	return Task{Exists: ValidKey(p, key)}, nil
}

// JiraConfig configures the Jira task provider.
type JiraConfig struct {
	// BaseURL is the Jira instance, for example https://example.atlassian.net.
	BaseURL string
	// User is set for Jira Cloud (basic auth with an API token); leave it
	// empty to send Token as a bearer token (Data Center personal token).
	User  string
	Token string
	// KeyPattern defaults to DefaultKeyPattern.
	KeyPattern string
	// CacheTTL is how long an answer is kept; default 1 minute.
	CacheTTL time.Duration
	// HTTPClient defaults to a client with a 10 second timeout.
	HTTPClient *http.Client
}

// Jira is a TaskProvider backed by Jira's REST API with a read-only token.
type Jira struct {
	cfg   JiraConfig
	base  string
	re    *regexp.Regexp
	cache *ttlCache[Task]
}

// NewJira returns a Jira task provider.
func NewJira(cfg JiraConfig) (*Jira, error) {
	if cfg.BaseURL == "" || cfg.Token == "" {
		return nil, errors.New("jira: base URL and token are required")
	}
	if cfg.KeyPattern == "" {
		cfg.KeyPattern = DefaultKeyPattern
	}
	re, err := regexp.Compile(cfg.KeyPattern)
	if err != nil {
		return nil, fmt.Errorf("task key pattern: %w", err)
	}
	if cfg.CacheTTL == 0 {
		cfg.CacheTTL = time.Minute
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &Jira{cfg: cfg, base: strings.TrimSuffix(cfg.BaseURL, "/"), re: re, cache: newTTLCache[Task]()}, nil
}

// KeyPattern implements TaskProvider.
func (j *Jira) KeyPattern() *regexp.Regexp { return j.re }

// Lookup implements TaskProvider. A ticket is done when its status belongs
// to Jira's "done" status category.
func (j *Jira) Lookup(ctx context.Context, key string) (Task, error) {
	if !ValidKey(j, key) {
		return Task{}, nil
	}
	if t, ok := j.cache.get(key); ok {
		return t, nil
	}
	h := http.Header{}
	if j.cfg.User != "" {
		req := http.Request{Header: h}
		req.SetBasicAuth(j.cfg.User, j.cfg.Token)
	} else {
		h.Set("Authorization", "Bearer "+j.cfg.Token)
	}
	var issue struct {
		Key    string `json:"key"`
		Fields struct {
			Status struct {
				StatusCategory struct {
					Key string `json:"key"`
				} `json:"statusCategory"`
			} `json:"status"`
		} `json:"fields"`
	}
	err := getJSON(ctx, j.cfg.HTTPClient, j.base+"/rest/api/2/issue/"+url.PathEscape(key)+"?fields=status", h, &issue)
	var t Task
	switch {
	case errors.Is(err, errNotFound):
	case err != nil:
		return Task{}, fmt.Errorf("jira: %w", err)
	default:
		t = Task{Exists: true, Done: issue.Fields.Status.StatusCategory.Key == "done"}
		if issue.Key != key {
			t.Key = issue.Key
		}
	}
	j.cache.put(key, t, j.cfg.CacheTTL)
	return t, nil
}
