package mcp

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Agent-Barcamp/agent-barcamp/internal/statusline"
)

func (s *server) statusTool(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
	hsid := ""
	if me, err := s.self(ctx); err == nil {
		hsid = me.HarnessSessionID
	}
	snap := statusline.Read(ctx, s.o.Helper, hsid)
	return textResult(statusline.Plain(statusline.Segments(snap, time.Now(), nil))), nil, nil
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
	tree := StatuslineTree(statusline.Segments(status, time.Now(), nil), snap.Thread.Model.DisplayName, snap.Thread.Workspace.Cwd)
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

var treeColors = map[statusline.Color]string{
	statusline.Green: "green", statusline.Red: "red", statusline.Yellow: "yellow", statusline.Gray: "status-metadata",
}

// StatuslineTree renders the line as a Codex statusline UI tree with
// version 1 elements: one text element whose styled children are the
// segments, keeping their spaces, so the text is the same as every other
// renderer's. The provider replaces Codex's own footer, so the model and the
// directory follow on the right.
func StatuslineTree(segments []statusline.Segment, model, cwd string) any {
	var parts []any
	for _, seg := range segments {
		color, ok := treeColors[seg.Color]
		if !ok && seg.Dim {
			color, ok = "status-metadata", true
		}
		if !ok {
			parts = append(parts, seg.Text)
			continue
		}
		parts = append(parts, node{Type: "text", Props: map[string]any{"color": color}, Children: []any{seg.Text}})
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
