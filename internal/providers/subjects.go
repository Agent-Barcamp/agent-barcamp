package providers

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
)

// SubjectState is what a subject provider knows about the thing a scope
// names.
type SubjectState struct {
	Exists bool
	// Ended is set for a ticket that is done, a merge request that was
	// merged or closed and a branch that was deleted.
	Ended bool
}

// SubjectProvider tells whether the subject of a scope ended. repo is empty
// for subjects that belong to no repository.
type SubjectProvider interface {
	Subject(ctx context.Context, repo, key string) (SubjectState, error)
}

// SubjectFunc is a SubjectProvider made of a function.
type SubjectFunc func(ctx context.Context, repo, key string) (SubjectState, error)

// Subject implements SubjectProvider.
func (f SubjectFunc) Subject(ctx context.Context, repo, key string) (SubjectState, error) {
	return f(ctx, repo, key)
}

// TicketSubjects asks the task provider about tickets, or returns nil when
// it never says that a ticket is done.
func TicketSubjects(p TaskProvider) SubjectProvider {
	if _, never := p.(*Pattern); never {
		return nil
	}
	return SubjectFunc(func(ctx context.Context, _, key string) (SubjectState, error) {
		t, err := p.Lookup(ctx, key)
		return SubjectState{Exists: t.Exists, Ended: t.Done}, err
	})
}

// SubjectLister is a subject provider that can name what exists, to suggest
// what a key that names nothing may misspell.
type SubjectLister interface {
	// Keys returns a bounded number of the repository's keys near key.
	Keys(ctx context.Context, repo, key string) ([]string, error)
}

// SubjectHistory is a subject provider that knows of subjects which are gone.
type SubjectHistory interface {
	// Existed reports whether the key named something of the repository.
	Existed(ctx context.Context, repo, key string) (bool, error)
}

// listed bounds the keys one question for a suggestion reads.
const listed = "per_page=100"

// MergeRequests tells about merge requests, by their number in a project.
func (g *GitLab) MergeRequests() SubjectProvider {
	return mergeRequests{g.subjects("merge_requests", func(found bool, state string) SubjectState {
		return SubjectState{Exists: found, Ended: state == "merged" || state == "closed"}
	})}
}

// Branches tells about branches: one that a known project does not have was
// deleted.
func (g *GitLab) Branches() SubjectProvider {
	return branches{g.subjects("repository/branches", func(found bool, _ string) SubjectState {
		return SubjectState{Exists: found, Ended: !found}
	})}
}

type gitlabSubjects struct {
	SubjectFunc
	g *GitLab
}

type mergeRequests struct{ gitlabSubjects }

// Keys implements SubjectLister with the merge requests updated last.
func (m mergeRequests) Keys(ctx context.Context, repo, _ string) ([]string, error) {
	var items []struct {
		IID int64 `json:"iid"`
	}
	err := m.g.list(ctx, repo, "merge_requests?order_by=updated_at&"+listed, &items)
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = strconv.FormatInt(it.IID, 10)
	}
	return out, err
}

type branches struct{ gitlabSubjects }

// Keys implements SubjectLister with the branches that start like key.
func (b branches) Keys(ctx context.Context, repo, key string) ([]string, error) {
	var items []struct {
		Name string `json:"name"`
	}
	start := []rune(key)
	err := b.g.list(ctx, repo, "repository/branches?search="+url.QueryEscape("^"+string(start[:min(len(start), 2)]))+"&"+listed, &items)
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.Name
	}
	return out, err
}

// Existed implements SubjectHistory: a deleted branch is still the source of
// its merge requests.
func (b branches) Existed(ctx context.Context, repo, key string) (bool, error) {
	var items []struct{}
	err := b.g.list(ctx, repo, "merge_requests?per_page=1&source_branch="+url.QueryEscape(key), &items)
	return len(items) > 0, err
}

// list reads one page of a project's collection; a project the token cannot
// see has none.
func (g *GitLab) list(ctx context.Context, repo, collection string, out any) error {
	p, err := g.project(ctx, repo)
	if err != nil || p.ID == 0 {
		return err
	}
	err = getJSON(ctx, g.cfg.HTTPClient, fmt.Sprintf("%s/projects/%d/%s", g.base, p.ID, collection), g.header(), out)
	if err != nil && !errors.Is(err, errNotFound) {
		return fmt.Errorf("gitlab: list: %w", err)
	}
	return nil
}

// subjects reads one item of a project's collection; answers are cached for
// NegativeTTL, as they change while somebody waits for them.
func (g *GitLab) subjects(collection string, state func(found bool, state string) SubjectState) gitlabSubjects {
	cache := newTTLCache[SubjectState]()
	return gitlabSubjects{g: g, SubjectFunc: func(ctx context.Context, repo, key string) (SubjectState, error) {
		id := repo + "\x00" + key
		if s, ok := cache.get(id); ok {
			return s, nil
		}
		p, err := g.project(ctx, repo)
		// a project the token cannot see says nothing about its items
		if err != nil || p.ID == 0 {
			return SubjectState{}, err
		}
		var item struct {
			State string `json:"state"`
		}
		err = getJSON(ctx, g.cfg.HTTPClient,
			fmt.Sprintf("%s/projects/%d/%s/%s", g.base, p.ID, collection, url.PathEscape(key)), g.header(), &item)
		if err != nil && !errors.Is(err, errNotFound) {
			return SubjectState{}, fmt.Errorf("gitlab: look up %s: %w", collection, err)
		}
		s := state(err == nil, item.State)
		cache.put(id, s, g.cfg.NegativeTTL)
		return s, nil
	}}
}
