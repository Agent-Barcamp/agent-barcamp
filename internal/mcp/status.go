package mcp

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/statusline"
)

// StatusOutput is barcamp_statusline's structured result.
type StatusOutput struct {
	// StatusLine is the status line as plain text.
	StatusLine string `json:"status_line"`
}

func (s *server) statusTool(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, StatusOutput, error) {
	var me api.HelperSession
	if found, err := s.self(ctx); err == nil {
		me = found
	} else if s.o.Getenv("CODEX_THREAD_ID") != "" {
		me.Harness = api.HarnessCodex
	}
	snap := statusline.Read(ctx, s.o.Helper, me.HarnessSessionID)
	segments := statusline.Segments(snap, time.Now(), statusline.OptionsFor(me.Harness))
	line := statusline.Plain(segments)
	return textResult(line), StatusOutput{StatusLine: line}, nil
}

// codexSnapshot is the part of Codex's statusline snapshot used here.
type codexSnapshot struct {
	Thread struct {
		ID    string `json:"id"`
		Model struct {
			DisplayName string `json:"display_name"`
		} `json:"model"`
		Workspace struct {
			Cwd string `json:"cwd"`
		} `json:"workspace"`
	} `json:"thread"`
}

func (s *server) statusline(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	var snap codexSnapshot
	if req.Params != nil && req.Params.Meta != nil {
		if raw, ok := req.Params.Meta[statuslineStateKey]; ok {
			data, _ := json.Marshal(raw)
			_ = json.Unmarshal(data, &snap)
		}
	}
	// a failed read would stop Codex's reader until the person reselects the
	// provider, so an absent helper is rendered, not returned as an error
	status := statusline.Read(ctx, s.o.Helper, snap.Thread.ID)
	codex := statusline.OptionsFor(api.HarnessCodex)
	tree := StatuslineTree(statusline.Segments(status, time.Now(), codex), snap.Thread.Model.DisplayName, snap.Thread.Workspace.Cwd)
	data, err := json.Marshal(tree)
	if err != nil {
		return nil, err
	}
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: StatuslineURI, MIMEType: "application/json", Text: string(data)}}}, nil
}

type node struct {
	Type     string         `json:"type"`
	Props    map[string]any `json:"props,omitempty"`
	Children []any          `json:"children"`
}

// treeColors are Codex's colours for the roles: the theme's own for
// states, so they follow it, and the ember every line shares.
var treeColors = map[statusline.Color]string{
	statusline.Brand: statusline.EmberHex, statusline.OK: "green", statusline.Error: "red",
	statusline.Attention: "yellow", statusline.Question: "blue", statusline.Muted: "status-metadata",
}

// StatuslineTree renders the line as a Codex statusline UI tree with
// version 1 elements: one text element whose styled children are the
// segments, keeping their spaces, so the text is the same as every other
// renderer's. The provider replaces Codex's own footer, so the model and the
// directory follow on the right.
func StatuslineTree(segments []statusline.Segment, model, cwd string) any {
	var parts []any
	for _, seg := range segments {
		props := map[string]any{}
		if color, ok := treeColors[seg.Color]; ok {
			props["color"] = color
		}
		if seg.Bold {
			props["weight"] = "bold"
		}
		if len(props) == 0 {
			parts = append(parts, seg.Text)
			continue
		}
		parts = append(parts, node{Type: "text", Props: props, Children: []any{seg.Text}})
	}
	children := []any{node{Type: "text", Props: map[string]any{"preserveWhitespace": true}, Children: parts}}
	var tail []string
	if model != "" {
		tail = append(tail, model)
	}
	if cwd != "" {
		tail = append(tail, filepath.Base(cwd))
	}
	if len(tail) > 0 {
		children = append(children,
			node{Type: "spacer", Children: []any{}},
			node{Type: "text", Props: map[string]any{"color": "status-model"}, Children: []any{strings.Join(tail, " · ")}})
	}
	return node{Type: "row", Props: map[string]any{"gap": 2}, Children: children}
}
