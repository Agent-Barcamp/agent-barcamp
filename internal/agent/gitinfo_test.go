package agent

import (
	"context"
	"os/exec"
	"regexp"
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

func TestTicketKey(t *testing.T) {
	re := regexp.MustCompile(DefaultTicketPattern)
	for branch, want := range map[string]string{
		"feat/PROJ-319-login": "PROJ-319",
		"fix/abc-1":           "",
		"main":                "",
		"A1-2":                "A1-2",
		"x/OPS2-77/more":      "OPS2-77",
	} {
		if got := TicketKey(branch, re); got != want {
			t.Errorf("TicketKey(%q) = %q, want %q", branch, got, want)
		}
	}
}

func TestResolveWork(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(cmd.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-q", "-b", "feat/PROJ-7-thing")
	run("remote", "add", "origin", "git@example.org:acme/api.git")
	w := resolveWork(context.Background(), dir, regexp.MustCompile(DefaultTicketPattern))
	if w != (WorkContext{Repo: "acme/api", Branch: "feat/PROJ-7-thing", Ticket: "PROJ-7"}) {
		t.Fatalf("resolveWork = %+v", w)
	}
}
