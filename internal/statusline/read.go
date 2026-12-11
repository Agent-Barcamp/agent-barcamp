package statusline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// Helper is the helper API call the status line needs.
type Helper interface {
	Do(ctx context.Context, method, path string, body, out any) error
}

// Read takes a snapshot of the helper's status for a session: absent when
// no helper answers on the socket, error when it answers badly.
func Read(ctx context.Context, h Helper, hsid string) Snapshot {
	snap := Snapshot{At: time.Now()}
	var st api.Status
	err := h.Do(ctx, http.MethodGet, "/v1/status?harness_session_id="+url.QueryEscape(hsid), nil, &st)
	var le *agent.LocalError
	var opErr *net.OpError
	switch {
	case err == nil:
		snap.Reason, snap.Status = ReasonOK, &st
	case errors.As(err, &le):
		snap.Reason = ReasonError
	case errors.As(err, &opErr):
		snap.Reason = ReasonAbsent
	default:
		snap.Reason = ReasonError
	}
	return snap
}

// ClaudeCode is the classic Claude Code statusLine command: it reads Claude
// Code's status JSON from in, takes session_id as the harness session id
// and prints the line with ANSI colours as getenv allows (ColorModeFrom).
// It never starts the helper, since it runs often and a session without
// the helper has nothing to show.
func ClaudeCode(ctx context.Context, h Helper, in io.Reader, out io.Writer, getenv func(string) string) error {
	var input struct {
		SessionID string `json:"session_id"`
	}
	_ = json.NewDecoder(io.LimitReader(in, 1<<20)).Decode(&input)
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	snap := Read(ctx, h, input.SessionID)
	_, err := fmt.Fprintln(out, ANSI(Segments(snap, time.Now(), Options{}), ColorModeFrom(getenv)))
	return err
}
