package statusline

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

type stubHelper struct {
	path   string
	status api.Status
	err    error
}

func (s *stubHelper) Do(_ context.Context, _, path string, _, out any) error {
	s.path = path
	if s.err != nil {
		return s.err
	}
	data, _ := json.Marshal(s.status)
	return json.Unmarshal(data, out)
}

func TestClaudeCodeCommand(t *testing.T) {
	h := &stubHelper{status: api.Status{Connected: true, Online: 2, Rooms: []api.StatusRoom{{Kind: api.RoomRepo, Key: "acme/api"}}, Memory: api.MemoryStatus{State: api.MemoryOff}}}
	var out bytes.Buffer
	if err := ClaudeCode(context.Background(), h, strings.NewReader(`{"session_id":"s-1","model":{"id":"x"}}`), &out); err != nil {
		t.Fatal(err)
	}
	if h.path != "/v1/status?harness_session_id=s-1" {
		t.Fatalf("asked %s", h.path)
	}
	if got := out.String(); !strings.Contains(got, "acme/api   2 online   memory ") || !strings.Contains(got, "\x1b[32m●") || !strings.HasSuffix(got, "\n") {
		t.Fatalf("line = %q", got)
	}

	out.Reset()
	absent := agent.Dial(filepath.Join(t.TempDir(), "none.sock"))
	_ = ClaudeCode(context.Background(), absent, strings.NewReader(`{}`), &out)
	if !strings.Contains(out.String(), "helper not running") {
		t.Fatalf("absent line = %q", out.String())
	}

	out.Reset()
	_ = ClaudeCode(context.Background(), &stubHelper{err: &agent.LocalError{Status: 500}}, strings.NewReader(`{}`), &out)
	if !strings.Contains(out.String(), "helper not answering") {
		t.Fatalf("error line = %q", out.String())
	}
}
