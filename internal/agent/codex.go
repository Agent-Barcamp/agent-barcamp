package agent

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// CodexDeliverer delivers the wake notice of a message (WakeNotice, never
// the message itself) into Codex sessions: an idle session gets the
// notice through `codex queue --thread <id> --message <text>`, which the
// TUI that has the thread open runs as a turn at once; a busy session gets
// it from the PostToolUse hook (additionalContext) or the Stop hook (a
// block whose reason continues the turn).
type CodexDeliverer struct {
	// Command is the codex binary; empty looks codex up on PATH.
	Command string
	// Home is CODEX_HOME; empty uses $CODEX_HOME, else ~/.codex.
	Home string
	// Timeout bounds one `codex queue` run; default 30 s.
	Timeout time.Duration
}

func (d *CodexDeliverer) home() string {
	if d.Home != "" {
		return d.Home
	}
	if v := os.Getenv("CODEX_HOME"); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".codex")
}

// Push queues the message on the thread.
func (d *CodexDeliverer) Push(ctx context.Context, s *Session, messageID, text string) error {
	command := d.Command
	if command == "" {
		path, err := exec.LookPath("codex")
		if err != nil {
			return fmt.Errorf("codex is not on PATH: %w", err)
		}
		command = path
	}
	timeout := d.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, command, "queue", "--thread", s.HarnessSessionID, "--message", text)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("codex queue: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// Busy is unknown from outside; the helper follows the session's hooks.
func (d *CodexDeliverer) Busy(*Session) (busy, known bool) { return false, false }

// Transcript is the thread's rollout file: the hooks' transcript_path, else
// the newest rollout-*-<thread>.jsonl under CODEX_HOME/sessions.
func (d *CodexDeliverer) Transcript(s *Session) string {
	if s.TranscriptPath != "" {
		return s.TranscriptPath
	}
	matches, _ := filepath.Glob(filepath.Join(d.home(), "sessions", "*", "*", "*", "rollout-*-"+s.HarnessSessionID+".jsonl"))
	if len(matches) == 0 {
		return ""
	}
	sort.Strings(matches)
	return matches[len(matches)-1]
}

// HookRoute is true: a busy Codex session takes messages at its hooks.
func (d *CodexDeliverer) HookRoute() bool { return true }
