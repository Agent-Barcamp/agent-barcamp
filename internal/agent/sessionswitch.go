package agent

import (
	"errors"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// A Claude Code process runs one session at a time, and /resume and /clear
// change which. The session it ran before ends then, and whatever still
// speaks of it, a plugin that kept its id above all, must not register it
// again. Claude Code's registry names the new session a moment after its
// hooks run: on /resume the SessionStart hook still finds the session before,
// and so no pid.

const (
	// lateAfterEnd is how long after its end a Claude Code session is only
	// registered again by a hook: anything else that close to the end was
	// sent before it.
	lateAfterEnd = time.Minute
	// registryLag is how long after a hook of a session the registry may
	// still name another one for its process.
	registryLag = 10 * time.Second
)

// hookAgent starts the User-Agent of the hooks, the helper API's only Go
// client that registers sessions, of every release; the mod's is another.
const hookAgent = "Go-http-client/"

// errStaleSession refuses a registration of a session its process left.
var errStaleSession = errors.New("the session ended: this registration of it is too late")

// A Claude Code transcript is named after its session id.
var sessionTranscript = regexp.MustCompile(`^([0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12})\.jsonl$`)

// foreignTranscript reports whether path is another Claude Code session's
// transcript.
func foreignTranscript(h api.Harness, hsid, path string) bool {
	m := sessionTranscript.FindStringSubmatch(filepath.Base(path))
	return h == api.HarnessClaudeCode && m != nil && !strings.EqualFold(m[1], hsid)
}

// staleLocked reports whether a registration comes too late: not from a
// hook, which runs for the session that starts, and with another session's
// transcript or right after its own session ended.
func (a *Agent) staleLocked(req api.HelperRegisterRequest, fromHook bool) bool {
	if req.Harness != api.HarnessClaudeCode || fromHook || req.PID > 0 {
		return false
	}
	if foreignTranscript(req.Harness, req.HarnessSessionID, req.TranscriptPath) {
		return true
	}
	at, ok := a.ended[req.HarnessSessionID]
	return ok && time.Since(at) < lateAfterEnd
}

// learnPIDLocked takes the process of a Claude Code session that has none
// from the registry, once that names it, and reports whether it did.
func (a *Agent) learnPIDLocked(s *Session) bool {
	d, ok := a.deliverers[s.Harness].(*ClaudeDeliverer)
	if !ok || s.PID > 0 {
		return false
	}
	e, ok := findClaudeEntry(d.home(), s.HarnessSessionID, 0)
	if !ok {
		return false
	}
	s.PID = e.PID
	a.endPreviousLocked(s)
	return true
}

// endPreviousLocked ends the other sessions of a Claude Code process that s
// now runs in, those not heard from since s was. Codex's app-server runs
// several sessions in one process.
func (a *Agent) endPreviousLocked(s *Session) {
	if s.Harness != api.HarnessClaudeCode || s.PID <= 0 {
		return
	}
	for hsid, other := range a.st.Sessions {
		if other != s && other.Harness == s.Harness && other.PID == s.PID && !other.LastHook.After(s.LastHook) {
			a.log.Printf("session %s: its process runs %s now", hsid, s.HarnessSessionID)
			a.endSessionLocked(hsid)
		}
	}
}

// leftLocked reports whether the process of s runs another session now, as
// Claude Code's registry says once it had time to follow the session's last
// hook, or, for a session without a process, as the transcript an earlier
// helper saved for it does.
func (a *Agent) leftLocked(s *Session) bool {
	if s.PID <= 0 {
		return foreignTranscript(s.Harness, s.HarnessSessionID, s.TranscriptPath)
	}
	if s.Harness != api.HarnessClaudeCode || time.Since(s.LastHook) < registryLag {
		return false
	}
	e, ok := a.claudeEntryOf(s.PID)
	return ok && e.SessionID != s.HarnessSessionID
}

// claudeEntryOf reads Claude Code's registry entry of the process pid.
func (a *Agent) claudeEntryOf(pid int) (claudeEntry, bool) {
	d, ok := a.deliverers[api.HarnessClaudeCode].(*ClaudeDeliverer)
	if !ok {
		return claudeEntry{}, false
	}
	return readClaudeEntry(filepath.Join(d.home(), "sessions", strconv.Itoa(pid)+".json"))
}
