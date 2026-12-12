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
	"strconv"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
)

// Helper is the helper API call the status line needs.
type Helper interface {
	Do(ctx context.Context, method, path string, body, out any) error
}

// Read takes a snapshot of the helper's status for a session: absent when
// no helper answers on the socket, error when it answers badly.
func Read(ctx context.Context, h Helper, hsid string) Snapshot {
	snap := Snapshot{At: time.Now()}
	var st agent.HelperStatus
	err := h.Do(ctx, http.MethodGet, "/v1/status?harness_session_id="+url.QueryEscape(hsid), nil, &st)
	var le *agent.LocalError
	var opErr *net.OpError
	switch {
	case err == nil:
		snap.Reason, snap.Status, snap.OptOut = ReasonOK, &st.Status, st.OptOut
	case errors.As(err, &le):
		snap.Reason = ReasonError
	case errors.As(err, &opErr):
		// a helper that does not run may be switched off
		snap.Reason, snap.OptOut = ReasonAbsent, agent.LocalOptOut(ConfigDir())
	default:
		snap.Reason = ReasonError
	}
	return snap
}

// ConfigDir is the workstation's config directory, whose settings say
// whether Agent Barcamp is switched off while no helper runs.
var ConfigDir = func() string {
	p, err := agent.DefaultPaths()
	if err != nil {
		return ""
	}
	return p.Config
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
	// the shell's COLUMNS, where Claude Code passes it on, is the line's width
	columns, _ := strconv.Atoi(getenv("COLUMNS"))
	_, err := fmt.Fprintln(out, ANSI(Segments(snap, time.Now(), Options{Columns: columns}), ColorModeFrom(getenv)))
	return err
}
