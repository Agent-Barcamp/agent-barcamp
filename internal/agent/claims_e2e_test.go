package agent_test

import (
	"context"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/mcp"
)

func TestWorkingOnClaimsEndToEnd(t *testing.T) {
	local, sessionID := agent.ClaimingSession(t)
	ctx := context.Background()
	serverT, clientT := sdk.NewInMemoryTransports()
	ss, err := mcp.NewServer(mcp.Options{Helper: local, Getenv: func(string) string { return "" },
		Ancestors: func() []int { return []int{os.Getpid()} }, Now: time.Now}).Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })

	workingOn := func(scope string) string {
		t.Helper()
		res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: "barcamp_working_on",
			Arguments: map[string]any{"text": "pipeline fix", "scopes": []string{scope}}})
		if err != nil || res.IsError {
			t.Fatalf("%v %+v", err, res)
		}
		return res.Content[0].(*sdk.TextContent).Text
	}
	claims := func() []string {
		t.Helper()
		var list []api.Responsibility
		if err := local.Do(ctx, http.MethodGet, "/v1/sessions/"+sessionID+"/responsibilities", nil, &list); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range list {
			if r.Kind == api.Claims {
				out = append(out, r.Scope.Key)
			}
		}
		return out
	}

	if text := workingOn("ci/pipline"); !strings.Contains(text, "pipeline fix") || !strings.Contains(text, "closest match is ci/pipeline") {
		t.Fatalf("misspelled: %q", text)
	}
	if got := claims(); got != nil {
		t.Fatalf("claimed %v", got)
	}
	workingOn("ci/pipeline")
	if got := claims(); !slices.Equal(got, []string{"ci/pipeline"}) {
		t.Fatalf("claimed %v", got)
	}
	if text := workingOn("docs"); !strings.Contains(text, "Released ci/pipeline") {
		t.Fatalf("moved on: %q", text)
	}
	if got := claims(); !slices.Equal(got, []string{"docs"}) {
		t.Fatalf("claimed %v", got)
	}
}
