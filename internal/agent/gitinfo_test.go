package agent

import (
	"testing"
)

func TestRepoPath(t *testing.T) {
	for remote, want := range map[string]string{
		"git@gitlab.example.org:acme/api.git":             "acme/api",
		"git@gitlab.example.org:acme/sub/api":             "acme/sub/api",
		"ssh://git@gitlab.example.org:2222/acme/api.git":  "acme/api",
		"https://user:secret@example.org/acme/api.git/":   "acme/api",
		"https://github.example/org/repo":                 "org/repo",
		"/srv/git/repo.git":                               "",
		"file:///srv/git/repo.git":                        "",
		"":                                                "",
		"gitlab.example.org:acme/api.git":                 "acme/api",
		"git@example.org:~/project.git":                   "project",
		"ssh://example.org/acme/deep/nested/project.git/": "acme/deep/nested/project",
	} {
		if got := RepoPath(remote); got != want {
			t.Errorf("RepoPath(%q) = %q, want %q", remote, got, want)
		}
	}
}
