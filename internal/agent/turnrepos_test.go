package agent

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client/fake"
)

// TestTurnsCarryTheRepositoriesTheyTouched checks that each uploaded turn
// names the repositories its records worked in and read from, not the one
// the session started in, that a turn outside any repository names none,
// and that the session follows the repository it works in now into that
// repository's room.
func TestTurnsCarryTheRepositoriesTheyTouched(t *testing.T) {
	apiDir := gitRepo(t, "git@example.com:acme/api.git", "main")
	vaultDir := gitRepo(t, "https://example.com/secret/vault.git", "main")
	scratch := t.TempDir()
	if err := os.WriteFile(filepath.Join(vaultDir, "config.yaml"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := fake.New(t)
	h := startHelper(t, srv, func(c *Config) {
		c.HoldWindow = time.Millisecond
		c.HeartbeatInterval = 20 * time.Millisecond
	})
	tr := &claudeTranscript{t: t, path: filepath.Join(h.dir, "r.jsonl")}
	reg := h.register(t, api.HelperRegisterRequest{Harness: api.HarnessClaudeCode, HarnessSessionID: "r1",
		TranscriptPath: tr.path, Cwd: apiDir, PID: os.Getpid()})
	if reg.Session.Repo != "acme/api" {
		t.Fatalf("registered in %q", reg.Session.Repo)
	}
	in := func(cwd string, r map[string]any) map[string]any {
		r["cwd"] = cwd
		return r
	}
	stop := func() {
		t.Helper()
		if err := h.local.Do(t.Context(), "POST", "/v1/sessions/r1/stop", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	turnRepos := func(seq int64) []string {
		t.Helper()
		var got []string
		eventually(t, "the upload of a turn", func() bool {
			for _, turn := range srv.Turns(reg.Session.ID) {
				if turn.TurnSeq == seq {
					got = turn.Repos
					return true
				}
			}
			return false
		})
		return got
	}

	// in acme/api, reading a file of secret/vault
	tr.add(in(apiDir, tr.record("user", "compare the configs")),
		in(apiDir, tr.record("assistant", []map[string]any{{"type": "tool_use", "name": "Read",
			"input": map[string]any{"file_path": filepath.Join(vaultDir, "config.yaml")}}})),
		in(apiDir, tr.record("assistant", []map[string]any{{"type": "text", "text": "They match."}})))
	tr.end()
	stop()
	if got := turnRepos(1); !slices.Equal(got, []string{"acme/api", "secret/vault"}) {
		t.Errorf("turn 1 repos %v", got)
	}

	// outside any repository
	tr.add(in(scratch, tr.record("user", "note something")),
		in(scratch, tr.record("assistant", []map[string]any{{"type": "text", "text": "Noted."}})))
	tr.end()
	stop()
	if got := turnRepos(2); got == nil || len(got) != 0 {
		t.Errorf("turn 2 repos %#v, want an empty list", got)
	}

	// in secret/vault
	tr.add(in(vaultDir, tr.record("user", "rotate the keys")),
		in(vaultDir, tr.record("assistant", []map[string]any{{"type": "text", "text": "Rotated."}})))
	tr.end()
	stop()
	if got := turnRepos(3); !slices.Equal(got, []string{"secret/vault"}) {
		t.Errorf("turn 3 repos %v", got)
	}
	eventually(t, "the session in secret/vault and its room", func() bool {
		s, _ := srv.Session(reg.Session.ID)
		return s.Repo == "secret/vault" &&
			slices.Contains(srv.SessionRooms(reg.Session.ID), api.RoomRef{Kind: api.RoomRepo, Key: "secret/vault"})
	})
	eventually(t, "the status line showing the room", func() bool {
		var st api.Status
		if err := h.local.Do(t.Context(), "GET", "/v1/status?harness_session_id=r1", nil, &st); err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(st.Rooms, func(r api.StatusRoom) bool { return r.Kind == api.RoomRepo && r.Key == "secret/vault" })
	})
}
