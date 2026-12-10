package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
)

// StaticRule grants the listed groups and people read access to the
// repositories matching any of the globs. In a glob, "*" matches within one
// path segment and "**" matches any number of segments.
type StaticRule struct {
	Groups []string `json:"groups,omitempty"`
	People []string `json:"people,omitempty"`
	Repos  []string `json:"repos"`
}

// StaticConfig is the file format of the static access provider.
type StaticConfig struct {
	Rules []StaticRule `json:"rules"`
}

// Static is an AccessProvider backed by a fixed mapping of groups and people
// to repository globs.
type Static struct {
	rules []StaticRule
}

// NewStatic returns a static provider for the given rules.
func NewStatic(cfg StaticConfig) (*Static, error) {
	for i, r := range cfg.Rules {
		if len(r.Repos) == 0 {
			return nil, fmt.Errorf("rule %d: no repos", i)
		}
		for _, g := range r.Repos {
			if g == "" || strings.HasPrefix(g, "/") || strings.HasSuffix(g, "/") {
				return nil, fmt.Errorf("rule %d: invalid repo glob %q", i, g)
			}
		}
	}
	return &Static{rules: cfg.Rules}, nil
}

// LoadStatic reads a static provider's JSON configuration file.
func LoadStatic(path string) (*Static, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg StaticConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return NewStatic(cfg)
}

func (r StaticRule) appliesTo(s Subject) bool {
	if slices.Contains(r.People, s.Person) {
		return true
	}
	return slices.ContainsFunc(r.Groups, s.InGroup)
}

func (r StaticRule) matches(repo string) bool {
	return slices.ContainsFunc(r.Repos, func(g string) bool { return MatchRepoGlob(g, repo) })
}

// CanRead implements AccessProvider.
func (p *Static) CanRead(_ context.Context, s Subject, repo string) (bool, error) {
	for _, r := range p.rules {
		if r.appliesTo(s) && r.matches(repo) {
			return true, nil
		}
	}
	return false, nil
}

// RepoExists implements AccessProvider: a repository exists if any rule
// matches it.
func (p *Static) RepoExists(_ context.Context, repo string) (bool, error) {
	for _, r := range p.rules {
		if r.matches(repo) {
			return true, nil
		}
	}
	return false, nil
}

// ReadableRepos implements AccessProvider. Globs cannot be enumerated, so it
// lists only the repositories that the subject's rules name literally.
func (p *Static) ReadableRepos(_ context.Context, s Subject) ([]string, error) {
	var out []string
	for _, r := range p.rules {
		if !r.appliesTo(s) {
			continue
		}
		for _, g := range r.Repos {
			if !strings.Contains(g, "*") && !slices.Contains(out, g) {
				out = append(out, g)
			}
		}
	}
	return out, nil
}

// MatchRepoGlob matches a repository path against a glob in which "*"
// matches any characters within one segment and "**" any number of segments.
func MatchRepoGlob(glob, repo string) bool {
	return matchSegments(strings.Split(glob, "/"), strings.Split(repo, "/"))
}

func matchSegments(glob, repo []string) bool {
	for len(glob) > 0 {
		if glob[0] == "**" {
			for i := 0; i <= len(repo); i++ {
				if matchSegments(glob[1:], repo[i:]) {
					return true
				}
			}
			return false
		}
		if len(repo) == 0 || !matchSegment(glob[0], repo[0]) {
			return false
		}
		glob, repo = glob[1:], repo[1:]
	}
	return len(repo) == 0
}

func matchSegment(glob, s string) bool {
	star := strings.IndexByte(glob, '*')
	if star < 0 {
		return glob == s
	}
	if !strings.HasPrefix(s, glob[:star]) {
		return false
	}
	rest, s := glob[star+1:], s[star:]
	for i := 0; i <= len(s); i++ {
		if matchSegment(rest, s[i:]) {
			return true
		}
	}
	return false
}
