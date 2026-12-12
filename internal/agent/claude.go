package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Claude Code keeps a registry entry per running session at
// <claude home>/sessions/<pid>.json. It names the session's inbox socket
// (messagingSocketPath), the inbox wire version (peerProtocol), the process
// start (procStart) and the session's status (idle or busy). The inbox token
// that other sessions use sits next to it in <pid>.<hash>.key, readable only
// by the user, under peerToken with the same procStart. Claude Code also
// exports the socket and a token to every process it starts, the
// SessionStart hook included, as CLAUDE_CODE_MESSAGING_SOCKET and
// CLAUDE_CODE_MESSAGING_TOKEN. Those are the variables of the session that
// started the process, which is another session when a hook runs for a
// nested or test session, so the hook hands them on only when the registry
// names that socket for the hook's own session (ClaudeInboxOf).

// ClaudeHome returns CLAUDE_CONFIG_DIR, else ~/.claude.
func ClaudeHome() string {
	if v := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude")
}

// claudeEntry is the part of a registry entry the helper reads.
type claudeEntry struct {
	PID          int    `json:"pid"`
	SessionID    string `json:"sessionId"`
	Socket       string `json:"messagingSocketPath"`
	PeerProtocol int    `json:"peerProtocol"`
	Status       string `json:"status"`
	Kind         string `json:"kind"`
	// ProcStart is clock ticks since boot on Linux, a ctime string on macOS.
	ProcStartRaw json.RawMessage `json:"procStart"`
	ProcStart    string          `json:"-"`
}

// knownPeerProtocol is the only inbox wire version the helper speaks.
const knownPeerProtocol = 1

func procStartString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

func readClaudeEntry(path string) (claudeEntry, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return claudeEntry{}, false
	}
	// the file may carry bytes after the record; decode the first value only
	var e claudeEntry
	if json.NewDecoder(bytes.NewReader(data)).Decode(&e) != nil || e.PID <= 0 || e.SessionID == "" {
		return claudeEntry{}, false
	}
	e.ProcStart = procStartString(e.ProcStartRaw)
	return e, true
}

// findClaudeEntry finds the registry entry of sessionID, looking at pid's
// entry first.
func findClaudeEntry(home, sessionID string, pid int) (claudeEntry, bool) {
	dir := filepath.Join(home, "sessions")
	if pid > 0 {
		if e, ok := readClaudeEntry(filepath.Join(dir, strconv.Itoa(pid)+".json")); ok && e.SessionID == sessionID {
			return e, true
		}
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, m := range matches {
		if e, ok := readClaudeEntry(m); ok && e.SessionID == sessionID && PIDAlive(e.PID) {
			return e, true
		}
	}
	return claudeEntry{}, false
}

// ClaudeInboxOf reports whether the registry names socket as the inbox of
// the running session sessionID.
func ClaudeInboxOf(home, sessionID, socket string) bool {
	e, ok := findClaudeEntry(home, sessionID, 0)
	return ok && socket != "" && e.Socket == socket
}

// claudeSocketOwner returns the running session whose registry entry names
// socket as its inbox, "" when none does.
func claudeSocketOwner(home, socket string) string {
	matches, _ := filepath.Glob(filepath.Join(home, "sessions", "*.json"))
	for _, m := range matches {
		if e, ok := readClaudeEntry(m); ok && e.Socket == socket && PIDAlive(e.PID) {
			return e.SessionID
		}
	}
	return ""
}

// ClaudeSessionPID returns the Claude Code process among pids (a hook's
// ancestors) whose registry entry is sessionID's; 0 when none is.
func ClaudeSessionPID(home, sessionID string, pids []int) int {
	for _, pid := range pids {
		if e, ok := readClaudeEntry(filepath.Join(home, "sessions", strconv.Itoa(pid)+".json")); ok && e.SessionID == sessionID {
			return pid
		}
	}
	return 0
}

// claudePeerToken reads the inbox token of entry from its key file. A key
// that records another process start never wins, so a leftover key of an
// earlier process with the same pid is not used.
func claudePeerToken(home string, e claudeEntry) string {
	matches, _ := filepath.Glob(filepath.Join(home, "sessions", strconv.Itoa(e.PID)+".*.key"))
	type key struct{ token, start string }
	var keys []key
	for _, m := range matches {
		data, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		var raw map[string]json.RawMessage
		if json.Unmarshal(data, &raw) != nil {
			continue
		}
		var token string
		if json.Unmarshal(raw["peerToken"], &token) != nil || token == "" {
			continue
		}
		keys = append(keys, key{token, procStartString(raw["procStart"])})
	}
	if e.ProcStart != "" {
		for _, k := range keys {
			if k.start == e.ProcStart {
				return k.token
			}
		}
	}
	if len(keys) == 1 && (keys[0].start == "" || e.ProcStart == "") {
		return keys[0].token
	}
	return ""
}

// ClaudeDeliverer delivers into Claude Code sessions through their inbox
// socket.
type ClaudeDeliverer struct {
	// Home is Claude Code's config directory; empty uses ClaudeHome().
	Home string
}

func (d *ClaudeDeliverer) home() string {
	if d.Home != "" {
		return d.Home
	}
	return ClaudeHome()
}

// errNoInbox means the session's inbox is unknown for now.
var errNoInbox = errors.New("the session's inbox socket is unknown")

// inbox returns the socket and token to use: the registry's, which follow a
// resumed session, else what the SessionStart hook passed, unless the
// registry names that socket for another session.
func (d *ClaudeDeliverer) inbox(s *Session) (socket, token string, err error) {
	if e, ok := findClaudeEntry(d.home(), s.HarnessSessionID, s.PID); ok && e.Socket != "" {
		if e.PeerProtocol != 0 && e.PeerProtocol != knownPeerProtocol {
			return "", "", fmt.Errorf("the session speaks inbox protocol %d, which this helper does not know", e.PeerProtocol)
		}
		token := claudePeerToken(d.home(), e)
		if token == "" && e.Socket == s.InboxSocket {
			token = s.InboxToken
		}
		return e.Socket, token, nil
	}
	if s.InboxSocket == "" {
		return "", "", errNoInbox
	}
	if owner := claudeSocketOwner(d.home(), s.InboxSocket); owner != "" && owner != s.HarnessSessionID {
		return "", "", errNoInbox
	}
	return s.InboxSocket, s.InboxToken, nil
}

// Busy reads the session's status from the registry.
func (d *ClaudeDeliverer) Busy(s *Session) (busy, known bool) {
	e, ok := findClaudeEntry(d.home(), s.HarnessSessionID, s.PID)
	if !ok || e.Status == "" {
		return false, false
	}
	return e.Status == "busy", true
}

// Transcript is the session's transcript file from its hooks.
func (d *ClaudeDeliverer) Transcript(s *Session) string { return s.TranscriptPath }

// HookRoute is false: the inbox reaches busy and idle sessions alike.
func (d *ClaudeDeliverer) HookRoute() bool { return false }

func randomUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%X-%X-%X-%X-%X", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// maxInboxLine is a little under the line length Claude Code accepts.
const maxInboxLine = 1_000_000

// InboxFrames returns what one delivery writes to an inbox: an auth line
// when there is a token, then the user message line, as Claude Code's own
// sessions write them (peer protocol 1).
func InboxFrames(token, messageID, text string) ([]byte, error) {
	var out []byte
	if token != "" {
		auth, _ := json.Marshal(map[string]string{"type": "auth", "token": token})
		out = append(append(out, auth...), '\n')
	}
	msg, err := json.Marshal(map[string]any{
		"type":     "user",
		"msg_id":   messageID,
		"uuid":     randomUUID(),
		"priority": "next",
		"message":  map[string]string{"role": "user", "content": text},
	})
	if err != nil {
		return nil, err
	}
	if len(msg) > maxInboxLine {
		return nil, fmt.Errorf("the message is %d bytes, past the %d an inbox accepts", len(msg), maxInboxLine)
	}
	return append(append(out, msg...), '\n'), nil
}

// Push writes a wake notice (WakeNotice) into the session's inbox. Success means the
// bytes were handed over; the inbox confirms nothing.
func (d *ClaudeDeliverer) Push(ctx context.Context, s *Session, messageID, text string) error {
	socket, token, err := d.inbox(s)
	if err != nil {
		return err
	}
	frames, err := InboxFrames(token, messageID, text)
	if err != nil {
		return err
	}
	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write(frames); err != nil {
		return err
	}
	// give the session a moment to read both lines before the socket closes
	if uc, ok := conn.(*net.UnixConn); ok {
		_ = uc.CloseWrite()
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 512)
	for {
		if _, err := conn.Read(buf); err != nil {
			return nil
		}
	}
}
