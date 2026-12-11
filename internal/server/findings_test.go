package server

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/scan"
)

// TestHeldTurnFindings checks that a held turn says where the re-scan found
// what it holds the turn for, with a masked hint and never the secret.
func TestHeldTurnFindings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scanner")
	script := "#!/bin/sh\ngrep -q FAKE-SECRET && echo '{\"DetectorName\":\"Fake\",\"Raw\":\"FAKE-SECRET-1234\"}' && " +
		"echo '{\"RuleID\":\"lined\",\"StartLine\":3}'\nexit 0\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	scanner, err := scan.NewCommand(path, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	r := newClusterWith(t, 1, nil, func(d *Deps) { d.Scanner = scanner })[0]
	alice := r.client(t, "dev:alice:acme-devs")
	a := alice.registerWorkingOn("a1", "acme/api", "x").Session.ID
	alice.must(http.StatusNoContent, "PUT", turnPath(a, 1), turnBody(1, te("first", "hello"),
		te("second", "line one\nkey FAKE-SECRET-1234 here")), nil)
	if more, err := r.srv.scanOnce(context.Background()); err != nil || !more {
		t.Fatalf("scan %v %v", more, err)
	}
	want := []api.ScanFinding{
		{Rule: "Fake", EntryKey: "second", Line: 2, Start: 13, End: 29, Hint: "FAKE…"},
		{Rule: "lined", EntryKey: "second", Line: 2},
	}
	check := func(where string, got []api.ScanFinding) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s findings %+v", where, got)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s finding %d: %+v, want %+v", where, i, got[i], want[i])
			}
		}
	}
	var in api.Inbox
	alice.must(http.StatusOK, "GET", "/api/v1/me/inbox", nil, &in)
	if len(in.Items) != 1 {
		t.Fatalf("inbox %+v", in)
	}
	check("inbox", in.Items[0].Findings)
	var turns []api.Turn
	alice.must(http.StatusOK, "GET", turnsPath(a), nil, &turns)
	check("turn", turns[0].Findings)
	if body := alice.raw("GET", "/api/v1/me/inbox"); strings.Contains(body, "FAKE-SECRET-1234") {
		t.Fatalf("the inbox shows the secret: %s", body)
	}
	alice.must(http.StatusNoContent, "POST", turnPath(a, 1)+"/release", nil, nil)
	turns = nil
	alice.must(http.StatusOK, "GET", turnsPath(a), nil, &turns)
	if turns[0].Findings != nil {
		t.Fatalf("released turn keeps findings %+v", turns[0].Findings)
	}
}

// raw returns the body of a request's answer.
func (c *client) raw(method, path string) string {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.base+path, nil)
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var b strings.Builder
	_, _ = io.Copy(&b, resp.Body)
	return b.String()
}

func TestMaskSecret(t *testing.T) {
	for in, want := range map[string]string{"": "", "abc": "a…", "abcdef": "ab…", "AKIAABCDEFGHIJKL": "AKIA…"} {
		if got := maskSecret(in); got != want {
			t.Errorf("maskSecret(%q) = %q, want %q", in, got, want)
		}
	}
}
