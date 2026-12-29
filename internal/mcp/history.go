package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// pastRow is a session that held a scope before.
type pastRow struct {
	Holder  string                 `json:"holder"`
	Session string                 `json:"session,omitempty"`
	Kind    api.ResponsibilityKind `json:"kind"`
	Scope   string                 `json:"scope"`
	Until   time.Time              `json:"until"`
}

// scopeHistory answers barcamp_history for a scope.
func (s *server) scopeHistory(ctx context.Context, in HistoryInput) (*mcp.CallToolResult, HistoryOutput, error) {
	var none HistoryOutput
	me, err := s.self(ctx)
	if err != nil {
		return nil, none, err
	}
	sc, err := api.ParseScope(in.Scope, me.Repo)
	if err != nil {
		return nil, none, err
	}
	// a file that is gone has a history too
	checked, err := s.checkScopes(ctx, me, []api.Scope{sc}, true)
	if err != nil {
		return nil, none, err
	}
	ask := url.Values{"history": {"1"}}
	if in.Before > 0 {
		ask.Set("before", strconv.FormatInt(in.Before, 10))
	}
	resp, sc, said, err := s.lookupScope(ctx, me, checked[0], true, ask)
	if err != nil {
		return nil, none, err
	}
	h := resp.History
	if h == nil {
		return nil, none, errors.New("no history for " + sc.Ref(me.Repo) + ": alerts and incidents keep none, you may not read " +
			"its repository or ticket, or the server is older")
	}
	out := HistoryOutput{Scope: sc.Ref(me.Repo), Messages: []historyRow{}, NextBefore: h.NextBefore}
	for _, p := range h.HeldBefore {
		out.HeldBefore = append(out.HeldBefore, pastRow{Holder: authorName(p.Holder), Session: p.Holder.SessionID,
			Kind: p.Kind, Scope: p.Scope.Ref(me.Repo), Until: p.Until})
	}
	cut := false
	for _, m := range h.Messages[:min(len(h.Messages), in.limit())] {
		r := rowOf(m.Message, maxHistoryBody)
		r.Room = roomName(api.Room{ID: m.Room.ID, Kind: m.Room.Kind, Key: m.Room.Key})
		cut = cut || r.CutBytes != 0
		out.Messages = append(out.Messages, r)
	}
	prefix := "History of " + out.Scope + ", newest first." + said + "\n"
	if cut {
		prefix += "Bodies with cut_bytes are cut: barcamp_message with the id shows a whole message.\n"
	}
	prefix += untrusted
	if len(out.HeldBefore) > 0 {
		data, err := json.Marshal(out.HeldBefore)
		if err != nil {
			return nil, none, err
		}
		prefix += "Held before: " + string(data) + "\n"
	}
	if len(out.Messages) == 0 {
		return textResult(prefix + "No messages."), out, nil
	}
	_, n, err := fitting(prefix, out.Messages)
	if err != nil {
		return nil, none, err
	}
	if n < len(h.Messages) {
		out.NextBefore = in.Before
		if n > 0 {
			out.NextBefore = out.Messages[n-1].Seq
		}
		out.Messages = out.Messages[:n]
	}
	if out.NextBefore > 0 {
		prefix = fmt.Sprintf("Older messages follow: call barcamp_history again with before=%d.\n", out.NextBefore) + prefix
	}
	text, _, err := fitting(prefix, out.Messages)
	if err != nil {
		return nil, none, err
	}
	return textResult(text), out, nil
}
