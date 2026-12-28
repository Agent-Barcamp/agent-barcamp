// Package providers holds the interfaces through which the server asks
// deployment-specific systems about repositories and tasks, and their
// implementations.
package providers

import (
	"context"
	"regexp"
	"slices"
)

// Subject is the person a question is asked for, with the groups the
// identity provider reported for them.
type Subject struct {
	Person string
	Groups []string
}

// InGroup reports whether the subject is a member of group. An empty group
// name matches nobody.
func (s Subject) InGroup(group string) bool {
	return group != "" && slices.Contains(s.Groups, group)
}

// AccessProvider answers whether a person may read a repository. It is
// asked about one repository at a time and never to list what a person may
// read: listing needs rights a deployment should not have to grant, such
// as GitLab's sudo scope. Search and room listing instead check the
// repositories of the items the server stores, so implementations should
// make CanRead cheap to call repeatedly, for example with a cache, and
// safe to call concurrently.
type AccessProvider interface {
	// CanRead reports whether the subject may read the repository.
	CanRead(ctx context.Context, subject Subject, repo string) (bool, error)
	// RepoExists reports whether the provider knows the repository.
	RepoExists(ctx context.Context, repo string) (bool, error)
}

// RepoSpeller is an access provider that knows how a repository is spelled.
type RepoSpeller interface {
	// RepoSpelling returns the repository's path as the provider writes it,
	// or "" if it does not know it.
	RepoSpelling(ctx context.Context, repo string) (string, error)
}

// Task is what a task provider knows about a ticket.
type Task struct {
	Exists bool
	Done   bool
	// Key is the key the provider files the ticket under when it is not the
	// one asked for, else "".
	Key string
}

// TaskProvider answers questions about tickets.
type TaskProvider interface {
	// KeyPattern matches ticket keys, for example in branch names.
	KeyPattern() *regexp.Regexp
	// Lookup reports whether the ticket exists and whether it is done.
	Lookup(ctx context.Context, key string) (Task, error)
}

// TicketFromBranch extracts the first ticket key from a branch name.
func TicketFromBranch(p TaskProvider, branch string) string {
	return p.KeyPattern().FindString(branch)
}

// ValidKey reports whether key is exactly one ticket key of the provider.
func ValidKey(p TaskProvider, key string) bool {
	loc := p.KeyPattern().FindStringIndex(key)
	return loc != nil && loc[0] == 0 && loc[1] == len(key)
}
