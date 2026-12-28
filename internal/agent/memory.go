package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/capture"
	"github.com/Agent-Barcamp/agent-barcamp/internal/client"
	"github.com/Agent-Barcamp/agent-barcamp/internal/redact"
)

// Session memory: hooks mark a session's transcript as changed; the capture
// loop reads the new records, redacts them as whole turns and queues each
// turn on disk; the upload loop sends a turn once its hold window passed.
// The queue lives in <state>/memory/, one file per session, readable only by
// the user. It outlives the session, so SessionEnd only queues and a later
// helper uploads what an earlier one left.

// memTurn is one captured turn in the local queue.
type memTurn struct {
	Seq int64 `json:"seq"`
	// ServerID is the server session the turn belongs to; empty until the
	// session is registered.
	ServerID string `json:"server_id,omitempty"`
	State    string `json:"state"`
	// Open marks a turn that was still running when it was captured.
	Open     bool      `json:"open,omitempty"`
	At       time.Time `json:"at"`
	QueuedAt time.Time `json:"queued_at"`
	// ReadyAt is when the hold window ends.
	ReadyAt time.Time `json:"ready_at"`
	// NextAt is when a failed upload is tried again.
	NextAt     time.Time  `json:"next_at,omitzero"`
	Attempts   int        `json:"attempts,omitempty"`
	UploadedAt *time.Time `json:"uploaded_at,omitempty"`
	Preview    string     `json:"preview,omitempty"`
	// Paths are the files the turn's tool calls edited, relative to the
	// session's directory, for recent_paths attributes.
	Paths []string `json:"paths,omitempty"`
	// Repos are the repositories the turn touched, never nil for a turn
	// captured since turns carry them; a turn queued before has none and
	// is uploaded without, to get its session's repository.
	Repos []string `json:"repos"`
	// Rev counts content changes, so an upload that raced a capture is
	// sent again.
	Rev int64 `json:"rev"`
	// Deleted marks a turn deleted while it uploaded; the upload loop
	// deletes it on the server once the upload returns.
	Deleted bool `json:"deleted,omitempty"`
	// Replace marks an uploaded turn whose entries changed: the server
	// keeps the first content of a key, so the turn is deleted there and
	// uploaded again.
	Replace bool `json:"replace,omitempty"`
	// OwnDeletes counts turn.deleted events of this turn caused by the
	// helper's own replacement, which must not drop it.
	OwnDeletes int `json:"own_deletes,omitempty"`
	// Entries are redacted. An uploaded turn keeps them only while open,
	// because the rest of the turn is redacted together with them.
	Entries []api.TranscriptEntry `json:"entries,omitempty"`
}

func (t *memTurn) unsent() bool {
	return t.State == api.TurnPending || t.State == api.TurnHeld || t.State == api.TurnFailed
}

// memSession is the capture state of one harness session.
type memSession struct {
	HSID       string      `json:"harness_session_id"`
	Harness    api.Harness `json:"harness"`
	ServerID   string      `json:"server_id,omitempty"`
	Transcript string      `json:"transcript,omitempty"`
	Private    bool        `json:"private,omitempty"`
	Ended      bool        `json:"ended,omitempty"`
	EndedAt    time.Time   `json:"ended_at,omitzero"`
	// Dirty asks for a capture once DirtyAt plus the settle time passed;
	// DirtyFinal says the turn ended (Stop, SessionEnd).
	Dirty       bool      `json:"dirty,omitempty"`
	DirtyFinal  bool      `json:"dirty_final,omitempty"`
	DirtyAt     time.Time `json:"dirty_at,omitzero"`
	LastCapture time.Time `json:"last_capture,omitzero"`
	// SkipToStart drops records until the next prompt: the rest of a turn
	// that was deleted or ran while the session was private.
	SkipToStart bool           `json:"skip_to_start,omitempty"`
	Cursor      capture.Cursor `json:"cursor"`
	NextSeq     int64          `json:"next_seq"`
	OpenSeq     int64          `json:"open_seq,omitempty"`
	LastUpload  *time.Time     `json:"last_upload,omitempty"`
	Turns       []*memTurn     `json:"turns"`
}

func (ms *memSession) turn(seq int64) *memTurn {
	for _, t := range ms.Turns {
		if t.Seq == seq {
			return t
		}
	}
	return nil
}

// memory is the helper's session memory state, guarded by Agent.mu.
type memory struct {
	sessions map[string]*memSession
	// unavailable is set while the server answers 501 to uploads.
	unavailable bool
	redactor    *redact.Redactor
	redactErr   error
	// capturing serializes captures per session.
	capMu sync.Mutex
	caps  map[string]*sync.Mutex
}

func (a *Agent) memoryDir() string { return filepath.Join(a.cfg.Paths.State, "memory") }

func memFile(dir, hsid string) string {
	sum := sha256.Sum256([]byte(hsid))
	return filepath.Join(dir, hex.EncodeToString(sum[:12])+".json")
}

// loadMemoryLocked reads the queue; every session gets a capture for what
// its transcript gained while no helper ran.
func (a *Agent) loadMemoryLocked() {
	files, _ := filepath.Glob(filepath.Join(a.memoryDir(), "*.json"))
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var ms memSession
		if err := json.Unmarshal(data, &ms); err != nil || ms.HSID == "" {
			a.log.Printf("ignoring unreadable memory file %s: %v", f, err)
			continue
		}
		for _, t := range ms.Turns {
			if t.State == api.TurnUploading {
				t.State = api.TurnPending // the helper stopped mid-upload
			}
		}
		// an earlier helper may have saved another session's transcript for
		// one without a process: it is not this session's to upload
		if s := a.st.Sessions[ms.HSID]; (s == nil || s.PID == 0) && foreignTranscript(ms.Harness, ms.HSID, ms.Transcript) {
			ms.Transcript, ms.Dirty = "", false
		}
		if ms.Transcript != "" && !ms.Dirty {
			ms.Dirty, ms.DirtyAt = true, time.Time{}
			s, live := a.st.Sessions[ms.HSID]
			ms.DirtyFinal = !live || s.State != api.StateBusy
		}
		a.mem.sessions[ms.HSID] = &ms
	}
}

func (a *Agent) persistMemLocked(ms *memSession) {
	data, err := json.Marshal(ms)
	if err == nil {
		err = writePrivate(memFile(a.memoryDir(), ms.HSID), data)
	}
	if err != nil {
		a.log.Printf("saving the memory queue of %s: %v", ms.HSID, err)
	}
}

// memForLocked returns the capture state of a session, creating it, and
// copies what the session knows into it.
func (a *Agent) memForLocked(s *Session) *memSession {
	ms, ok := a.mem.sessions[s.HarnessSessionID]
	if !ok {
		ms = &memSession{HSID: s.HarnessSessionID, Harness: s.Harness, NextSeq: 1}
		a.mem.sessions[s.HarnessSessionID] = ms
	}
	if ms.Ended {
		// a resumed session: keep the cursor so nothing is captured twice
		ms.Ended, ms.EndedAt = false, time.Time{}
	}
	if s.ServerID != "" && s.ServerID != ms.ServerID {
		if ms.ServerID != "" {
			// a new server session numbers its turns from 1 again
			ms.NextSeq, ms.OpenSeq = 1, 0
		}
		ms.ServerID = s.ServerID
	}
	if t := a.transcriptOf(s); t != "" {
		ms.Transcript = t
	}
	ms.Private = s.Private
	return ms
}

func (a *Agent) transcriptOf(s *Session) string {
	if s.PID == 0 && foreignTranscript(s.Harness, s.HarnessSessionID, s.TranscriptPath) {
		return ""
	}
	if s.TranscriptPath != "" {
		return s.TranscriptPath
	}
	if d := a.deliverers[s.Harness]; d != nil {
		return d.Transcript(s)
	}
	return ""
}

// syncMemLocked updates a session's capture state after a change of the
// session.
func (a *Agent) syncMemLocked(s *Session) {
	a.persistMemLocked(a.memForLocked(s))
}

// markDirtyLocked asks for a capture of the session; final says its turn
// ended.
func (a *Agent) markDirtyLocked(s *Session, final bool) {
	ms := a.memForLocked(s)
	ms.Dirty, ms.DirtyAt = true, time.Now()
	ms.DirtyFinal = ms.DirtyFinal || final
	a.persistMemLocked(ms)
}

// endMemLocked records that a session ended: what its transcript gained
// is captured and queued, and the queue stays until it is uploaded.
func (a *Agent) endMemLocked(s *Session) {
	ms := a.memForLocked(s)
	ms.Ended, ms.EndedAt = true, time.Now()
	ms.Dirty, ms.DirtyFinal, ms.DirtyAt = true, true, time.Now()
	a.persistMemLocked(ms)
}

func (a *Agent) capLock(hsid string) *sync.Mutex {
	a.mem.capMu.Lock()
	defer a.mem.capMu.Unlock()
	if a.mem.caps == nil {
		a.mem.caps = map[string]*sync.Mutex{}
	}
	m, ok := a.mem.caps[hsid]
	if !ok {
		m = &sync.Mutex{}
		a.mem.caps[hsid] = m
	}
	return m
}

// captureMode says what a capture does with the records it reads.
type captureMode int

const (
	captureCheckpoint captureMode = iota // the turn may still run
	captureFinal                         // the turn ended
	captureSkip                          // read past everything, queue nothing
)

// errMemoryOff means capture is disabled, because the redactor could not
// be set up.
var errMemoryOff = errors.New("session memory capture is off")

// capture reads what the session's transcript gained since the last
// capture and queues it as redacted turns.
func (a *Agent) capture(hsid string, mode captureMode) error {
	l := a.capLock(hsid)
	l.Lock()
	defer l.Unlock()

	a.mu.Lock()
	ms, ok := a.mem.sessions[hsid]
	if !ok {
		a.mu.Unlock()
		return errUnknownSession
	}
	if a.mem.redactor == nil {
		a.mu.Unlock()
		return errMemoryOff
	}
	harness, path, private := ms.Harness, ms.Transcript, ms.Private
	var cwd, workDir string
	if s, ok := a.st.Sessions[hsid]; ok {
		cwd, workDir = s.Cwd, s.workDir()
	}
	cur := ms.Cursor.Clone()
	a.mu.Unlock()
	if path == "" {
		return nil
	}
	opts := capture.Options{MaxToolOutput: a.cfg.MaxToolOutput}
	var entries []capture.Entry
	var err error
	switch harness {
	case api.HarnessClaudeCode:
		entries, err = capture.ReadClaude(path, &cur, opts)
	case api.HarnessCodex:
		entries, err = capture.ReadCodex(path, &cur, opts)
	default:
		return nil
	}
	if err != nil && !os.IsNotExist(err) {
		a.log.Printf("reading the transcript of %s: %v", hsid, err)
	}
	if private || mode == captureSkip {
		a.mu.Lock()
		ms.Cursor = cur
		ms.LastCapture = time.Now()
		if mode == captureSkip || len(entries) > 0 {
			ms.SkipToStart = true
		}
		a.persistMemLocked(ms)
		a.mu.Unlock()
		return nil
	}
	segments := capture.Segments(entries)

	// plan under the lock, redact outside it
	a.mu.Lock()
	if ms.SkipToStart && len(segments) > 0 && segments[0].Continues {
		segments = segments[1:]
	}
	if len(entries) > 0 && hasStart(entries) {
		ms.SkipToStart = false
	}
	var target *memTurn
	var prior []api.TranscriptEntry
	if len(segments) > 0 && segments[0].Continues {
		target = a.continuationLocked(ms)
		if target != nil {
			prior = append(prior, target.Entries...)
		}
	}
	a.mu.Unlock()

	// captures of one session run one at a time, so only a deletion can
	// change the target meanwhile
	redacted := make([][]api.TranscriptEntry, len(segments))
	for i, seg := range segments {
		var p []api.TranscriptEntry
		if i == 0 && target != nil {
			p = prior
		}
		redacted[i] = a.redactTurn(p, seg.Entries)
	}
	repos, lastDir := a.segmentRepos(segments, workDir)

	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for i, seg := range segments {
		entries := redacted[i]
		var t *memTurn
		if i == 0 && seg.Continues {
			if target != nil && (ms.turn(target.Seq) != target || target.Deleted) {
				// deleted while it was redacted: the rest of it goes too
				continue
			}
			t = target
			if t == nil && len(seg.Entries) == 0 {
				// the end of a turn that is no longer queued
				if seg.Closed {
					ms.OpenSeq = 0
				}
				continue
			}
		}
		if t == nil {
			t = &memTurn{Seq: ms.NextSeq, QueuedAt: now}
			ms.NextSeq++
			if len(entries) > 0 {
				t.At = entries[0].At
			}
			if t.At.IsZero() {
				t.At = now
			}
			ms.Turns = append(ms.Turns, t)
		}
		if len(seg.Entries) > 0 {
			if t.UploadedAt != nil && changedPrefix(t.Entries, entries) {
				t.Replace = true
			}
			t.Entries = entries
			t.Rev++
			if t.State == api.TurnUploaded {
				t.QueuedAt = now
			}
			if t.State != api.TurnHeld && t.State != api.TurnQuarantined {
				t.State = api.TurnPending
				t.ReadyAt = now.Add(a.cfg.HoldWindow)
				t.Attempts, t.NextAt = 0, time.Time{}
			}
			t.Preview = preview(t.Entries)
			t.Paths = appendNew(t.Paths, editedPaths(cwd, seg.Entries)...)
			t.Repos = api.UnionRepos(t.Repos, repos[i])
		}
		last := i == len(segments)-1
		t.Open = !(seg.Closed || (last && mode == captureFinal))
		if t.Open {
			ms.OpenSeq = t.Seq
		} else if ms.OpenSeq == t.Seq {
			ms.OpenSeq = 0
		}
		if !t.Open && t.State == api.TurnUploaded {
			t.Entries = nil
		}
	}
	if mode == captureFinal && ms.OpenSeq != 0 {
		if t := ms.turn(ms.OpenSeq); t != nil {
			t.Open = false
			if t.State == api.TurnUploaded {
				t.Entries = nil
			}
		}
		ms.OpenSeq = 0
	}
	ms.Cursor = cur
	ms.LastCapture = now
	a.persistMemLocked(ms)
	a.kickMem()
	a.noteWorkLocked(hsid, lastDir, repos)
	return nil
}

// segmentRepos returns the repositories each segment's records touched:
// those of their working directories and of the paths their tool calls
// name. A segment whose records name no directory works in dir, the
// directory the session worked in before. It also returns the working
// directory recorded last, or "".
func (a *Agent) segmentRepos(segments []capture.Segment, dir string) ([][]string, string) {
	settings, err := loadSettings(a.cfg.Paths.Config)
	a.noteConfigProblem(err)
	out := make([][]string, len(segments))
	workDir := ""
	for i, seg := range segments {
		var paths []string
		for _, p := range slices.Concat(seg.Cwds, seg.Touched) {
			if !filepath.IsAbs(p) && !strings.HasPrefix(p, "~") && dir != "" {
				p = filepath.Join(dir, p)
			}
			paths = append(paths, p)
		}
		if n := len(seg.Cwds); n > 0 {
			workDir, dir = seg.Cwds[n-1], seg.Cwds[n-1]
		}
		if len(paths) == 0 && dir != "" {
			paths = []string{dir}
		}
		out[i] = a.repos.resolve(context.Background(), settings.Repository, paths)
	}
	return out, workDir
}

// noteWorkLocked records where a session works now and which
// repositories its turns touched; the next heartbeat, which it brings
// forward, tells the server and joins their rooms.
func (a *Agent) noteWorkLocked(hsid, workDir string, repos [][]string) {
	s, ok := a.st.Sessions[hsid]
	if !ok {
		return
	}
	changed := false
	if workDir != "" && workDir != s.WorkDir {
		s.WorkDir, changed = workDir, true
	}
	for _, rs := range repos {
		for _, r := range rs {
			if !slices.Contains(s.Touched, r) {
				s.Touched, changed = append(s.Touched, r), true
			}
		}
	}
	if !changed {
		return
	}
	a.persistLocked()
	select {
	case a.beatNow <- struct{}{}:
	default:
	}
}

// changedPrefix reports whether redacting a turn together with new records
// changed the content of records it already had.
func changedPrefix(old, now []api.TranscriptEntry) bool {
	for i := range old {
		if i >= len(now) || old[i].Content != now[i].Content {
			return true
		}
	}
	return false
}

func hasStart(entries []capture.Entry) bool {
	for _, e := range entries {
		if e.Start {
			return true
		}
	}
	return false
}

// continuationLocked returns the turn that records without a prompt of
// their own belong to: the open turn, else the last turn while it has not
// left the workstation.
func (a *Agent) continuationLocked(ms *memSession) *memTurn {
	if ms.OpenSeq != 0 {
		if t := ms.turn(ms.OpenSeq); t != nil && !t.Deleted {
			return t
		}
	}
	if n := len(ms.Turns); n > 0 {
		if t := ms.Turns[n-1]; t.unsent() && !t.Deleted {
			return t
		}
	}
	return nil
}

// redactTurn redacts a turn's new records together with its earlier,
// already redacted ones, so a secret that spans both is found.
func (a *Agent) redactTurn(prior []api.TranscriptEntry, entries []capture.Entry) []api.TranscriptEntry {
	parts := make([]string, 0, len(prior)+len(entries))
	for _, e := range prior {
		parts = append(parts, e.Content)
	}
	for _, e := range entries {
		parts = append(parts, e.Content)
	}
	out, counts := a.mem.redactor.Redact(parts)
	result := make([]api.TranscriptEntry, 0, len(parts))
	for i, e := range prior {
		e.Content = out[i]
		e.Redactions = mergeRedactions(e.Redactions, counts[i])
		result = append(result, e)
	}
	for j, e := range entries {
		i := len(prior) + j
		result = append(result, api.TranscriptEntry{
			Key: e.Key, At: e.At, Role: e.Role, Content: out[i], Redactions: mergeRedactions(nil, counts[i]), Subagent: e.Subagent,
		})
	}
	return result
}

func mergeRedactions(have []api.Redaction, add map[string]int) []api.Redaction {
	if len(add) == 0 {
		return have
	}
	counts := map[string]int{}
	for _, r := range have {
		counts[r.Rule] += r.Count
	}
	for rule, n := range add {
		counts[rule] += n
	}
	out := make([]api.Redaction, 0, len(counts))
	for rule, n := range counts {
		out = append(out, api.Redaction{Rule: rule, Count: n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rule < out[j].Rule })
	return out
}

// editedPaths returns the files the entries' tool calls edited, relative
// to the session's directory cwd.
func editedPaths(cwd string, entries []capture.Entry) []string {
	var paths []string
	for _, e := range entries {
		paths = append(paths, e.Paths...)
	}
	return relativePaths(cwd, paths)
}

// appendNew appends the values that list does not hold yet.
func appendNew(list []string, values ...string) []string {
	for _, v := range values {
		if !slices.Contains(list, v) {
			list = append(list, v)
		}
	}
	return list
}

// preview is the first line of the turn's prompt, redacted like the rest.
func preview(entries []api.TranscriptEntry) string {
	for _, e := range entries {
		if e.Role != "user" || e.Subagent != "" {
			continue
		}
		line, _, _ := strings.Cut(strings.TrimSpace(e.Content), "\n")
		if r := []rune(line); len(r) > 80 {
			line = string(r[:79]) + "…"
		}
		return line
	}
	return ""
}

// --- loops -------------------------------------------------------------------

// captureLoop captures sessions whose transcript changed, and long turns
// every CheckpointInterval.
func (a *Agent) captureLoop(ctx context.Context) {
	t := time.NewTicker(a.cfg.Tick)
	defer t.Stop()
	for {
		a.captureDue()
		a.pruneMemory()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *Agent) captureDue() {
	type job struct {
		hsid string
		mode captureMode
	}
	var jobs []job
	now := time.Now()
	a.mu.Lock()
	if a.mem.redactor == nil {
		a.mu.Unlock()
		return
	}
	for hsid, ms := range a.mem.sessions {
		s, live := a.st.Sessions[hsid]
		if live && ms.Transcript == "" {
			ms.Transcript = a.transcriptOf(s)
		}
		switch {
		case ms.Dirty && now.Sub(ms.DirtyAt) >= a.cfg.StopSettle:
			mode := captureCheckpoint
			if ms.DirtyFinal {
				mode = captureFinal
			}
			ms.Dirty, ms.DirtyFinal = false, false
			jobs = append(jobs, job{hsid, mode})
		case live && s.State == api.StateBusy && now.Sub(ms.LastCapture) >= a.cfg.CheckpointInterval:
			ms.LastCapture = now
			jobs = append(jobs, job{hsid, captureCheckpoint})
		}
	}
	a.mu.Unlock()
	for _, j := range jobs {
		if err := a.capture(j.hsid, j.mode); err != nil && !errors.Is(err, errUnknownSession) {
			a.log.Printf("capturing %s: %v", j.hsid, err)
		}
	}
}

// pruneMemory forgets ended sessions once nothing of theirs waits and the
// harness has cleaned up their transcript.
func (a *Agent) pruneMemory() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for hsid, ms := range a.mem.sessions {
		if !ms.Ended || time.Since(ms.EndedAt) < a.cfg.CleanupPeriod {
			continue
		}
		waiting := false
		for _, t := range ms.Turns {
			if t.unsent() || t.State == api.TurnUploading || t.State == api.TurnQuarantined {
				waiting = true
			}
		}
		if waiting {
			continue
		}
		delete(a.mem.sessions, hsid)
		_ = os.Remove(memFile(a.memoryDir(), hsid))
	}
}

func (a *Agent) uploadLoop(ctx context.Context) {
	t := time.NewTicker(a.cfg.Tick)
	defer t.Stop()
	for {
		a.uploadReady(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.memWake:
		}
	}
}

type uploadJob struct {
	hsid     string
	serverID string
	seq      int64
	rev      int64
	replace  bool
	entries  []api.TranscriptEntry
	repos    []string
}

func (a *Agent) uploadReady(ctx context.Context) {
	c := a.serverClient()
	if c == nil {
		return
	}
	now := time.Now()
	var jobs []uploadJob
	a.mu.Lock()
	for hsid, ms := range a.mem.sessions {
		changed := false
		for _, t := range ms.Turns {
			ready := (t.State == api.TurnPending && !t.ReadyAt.After(now)) || (t.State == api.TurnFailed && !t.NextAt.After(now))
			if !ready {
				continue
			}
			if t.ServerID == "" {
				t.ServerID = ms.ServerID
			}
			if t.ServerID == "" {
				continue // registered later
			}
			t.State = api.TurnUploading
			changed = true
			if t.Replace {
				t.OwnDeletes++
			}
			jobs = append(jobs, uploadJob{hsid, t.ServerID, t.Seq, t.Rev, t.Replace, append([]api.TranscriptEntry(nil), t.Entries...),
				slices.Clone(t.Repos)})
		}
		if changed {
			a.persistMemLocked(ms)
		}
	}
	a.mu.Unlock()
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].seq < jobs[j].seq })
	for _, j := range jobs {
		a.finishUpload(ctx, c, j, a.sendTurn(ctx, c, j))
	}
}

// maxBatchEntries is the most entries the server takes in one request.
const maxBatchEntries = 10_000

// sendTurn uploads a turn in as many requests as its size needs. The server
// appends the entries it does not hold yet, so a retry may send all again.
func (a *Agent) sendTurn(ctx context.Context, c *client.Client, j uploadJob) error {
	do := func(method string, body any) error {
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return c.Do(rctx, method, turnPath(j.serverID, j.seq), body, nil, nil)
	}
	if j.replace {
		if err := do(http.MethodDelete, nil); err != nil {
			return err
		}
	}
	batches, err := splitEntries(j.entries, a.cfg.UploadBatchSize)
	if err != nil {
		return err
	}
	for _, entries := range batches {
		if err := do(http.MethodPut, api.UploadTurnRequest{TurnSeq: j.seq, Entries: entries, Repos: j.repos}); err != nil {
			return err
		}
		if !a.batchStored(j) {
			return nil // deleted meanwhile: finishUpload deletes what arrived
		}
	}
	return nil
}

// batchStored records that the server holds a part of the turn, which a
// deletion must reach even if the rest never arrives. It reports whether
// the turn is still wanted.
func (a *Agent) batchStored(j uploadJob) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	ms := a.mem.sessions[j.hsid]
	if ms == nil {
		return false
	}
	t := ms.turn(j.seq)
	if t == nil {
		return false
	}
	if t.UploadedAt == nil {
		now := time.Now()
		t.UploadedAt = &now
		a.persistMemLocked(ms)
	}
	return !t.Deleted
}

// splitEntries cuts entries into batches of at most size bytes of JSON; an
// entry larger than that gets a batch of its own.
func splitEntries(entries []api.TranscriptEntry, size int) ([][]api.TranscriptEntry, error) {
	var batches [][]api.TranscriptEntry
	start, used := 0, 0
	for i, e := range entries {
		data, err := json.Marshal(e)
		if err != nil {
			return nil, err
		}
		n := len(data) + 1 // the comma
		if i > start && (used+n > size || i-start == maxBatchEntries) {
			batches = append(batches, entries[start:i])
			start, used = i, 0
		}
		used += n
	}
	return append(batches, entries[start:]), nil
}

func turnPath(serverID string, seq int64) string {
	return "/api/v1/sessions/" + url.PathEscape(serverID) + "/turns/" + strconv.FormatInt(seq, 10)
}

func (a *Agent) finishUpload(ctx context.Context, c *client.Client, j uploadJob, err error) {
	a.mu.Lock()
	ms := a.mem.sessions[j.hsid]
	var t *memTurn
	if ms != nil {
		t = ms.turn(j.seq)
	}
	// a failed upload of a deleted turn may have left a part, or an earlier
	// version, on the server
	deleteAfter := t == nil || (t.Deleted && (err == nil || t.UploadedAt != nil))
	if err != nil && client.CodeOf(err) == "memory_off" && t != nil {
		// the person switched memory off for their account: the server keeps
		// nothing of this session, so nothing more is captured or kept here
		a.log.Printf("session %s: memory is off for the account; the session is private", j.hsid)
		ms.Turns = dropTurn(ms.Turns, t.Seq)
		if s, ok := a.st.Sessions[j.hsid]; ok {
			s.Private = true
			a.syncMemLocked(s)
			a.persistLocked()
		}
		a.persistMemLocked(ms)
		a.mu.Unlock()
		return
	}
	if err != nil {
		a.log.Printf("uploading turn %d of %s: %v", j.seq, j.serverID, err)
		if client.StatusOf(err) == http.StatusNotImplemented {
			a.mem.unavailable = true
		}
		if t != nil && t.State == api.TurnUploading {
			if t.Deleted {
				ms.Turns = dropTurn(ms.Turns, t.Seq)
			} else {
				t.State = api.TurnFailed
				t.Attempts++
				t.NextAt = time.Now().Add(a.uploadBackoff(t.Attempts, client.StatusOf(err)))
			}
		}
		if ms != nil {
			a.persistMemLocked(ms)
		}
		a.mu.Unlock()
		if deleteAfter {
			a.deleteUploaded(ctx, c, j)
		}
		return
	}
	a.mem.unavailable = false
	if ms != nil {
		now := time.Now()
		ms.LastUpload = &now
		if t != nil && j.replace {
			t.Replace = false
		}
		if t != nil && !t.Deleted && t.State == api.TurnUploading && t.Rev == j.rev {
			t.State, t.UploadedAt, t.Attempts = api.TurnUploaded, &now, 0
			if !t.Open {
				t.Entries = nil
			}
		} else if t != nil && t.Deleted {
			ms.Turns = dropTurn(ms.Turns, t.Seq)
		} else if t != nil && t.State == api.TurnUploading {
			t.State = api.TurnPending // changed while it uploaded
		}
		a.persistMemLocked(ms)
	}
	a.mu.Unlock()
	if deleteAfter {
		a.deleteUploaded(ctx, c, j)
	}
}

// deleteUploaded deletes a turn on the server that its person deleted while
// it uploaded.
func (a *Agent) deleteUploaded(ctx context.Context, c *client.Client, j uploadJob) {
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := c.Do(dctx, http.MethodDelete, turnPath(j.serverID, j.seq), nil, nil, nil); err != nil {
		a.log.Printf("deleting turn %d of %s after its upload: %v", j.seq, j.serverID, err)
	}
}

func (a *Agent) uploadBackoff(attempts, status int) time.Duration {
	// the server has no memory, or refuses the turn (a private session):
	// retrying soon cannot help
	if status == http.StatusNotImplemented || (status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests) {
		return 10 * time.Minute
	}
	b := a.cfg.MinBackoff << min(attempts-1, 16)
	if b > a.cfg.UploadMaxBackoff || b <= 0 {
		b = a.cfg.UploadMaxBackoff
	}
	return b
}

func dropTurn(turns []*memTurn, seq int64) []*memTurn {
	out := turns[:0:0]
	for _, t := range turns {
		if t.Seq != seq {
			out = append(out, t)
		}
	}
	return out
}

// memoryBusyLocked reports whether turns wait for their hold window or an
// upload, which keeps an idle helper running.
func (a *Agent) memoryBusyLocked() bool {
	for _, ms := range a.mem.sessions {
		if ms.Dirty {
			return true
		}
		for _, t := range ms.Turns {
			if t.State == api.TurnPending || t.State == api.TurnUploading {
				return true
			}
		}
	}
	return false
}

// --- events ------------------------------------------------------------------

func (a *Agent) memSessionByServerIDLocked(id string) *memSession {
	if id == "" {
		return nil
	}
	for _, ms := range a.mem.sessions {
		if ms.ServerID == id {
			return ms
		}
		for _, t := range ms.Turns {
			if t.ServerID == id {
				return ms
			}
		}
	}
	return nil
}

// turnEventLocked applies turn.quarantined and turn.deleted.
func (a *Agent) turnEventLocked(ev api.Event) {
	ms := a.memSessionByServerIDLocked(ev.SessionID)
	if ms == nil {
		return
	}
	switch ev.Type {
	case api.EventTurnQuarantined:
		t := ms.turn(ev.TurnSeq)
		if t == nil {
			t = &memTurn{Seq: ev.TurnSeq, ServerID: ev.SessionID, At: ev.At}
			ms.Turns = append(ms.Turns, t)
			sort.Slice(ms.Turns, func(i, j int) bool { return ms.Turns[i].Seq < ms.Turns[j].Seq })
		}
		t.State = api.TurnQuarantined
	case api.EventTurnReleased:
		if t := ms.turn(ev.TurnSeq); t != nil && t.State == api.TurnQuarantined {
			t.State = api.TurnUploaded
		}
	case api.EventTurnDeleted:
		keep := ms.Turns[:0:0]
		for _, t := range ms.Turns {
			mine := t.ServerID == ev.SessionID || (t.ServerID == "" && ms.ServerID == ev.SessionID)
			if mine && ev.TurnSeq != 0 && t.Seq == ev.TurnSeq && t.OwnDeletes > 0 {
				t.OwnDeletes--
				keep = append(keep, t)
				continue
			}
			if mine && (ev.TurnSeq == 0 || t.Seq == ev.TurnSeq) && t.State != api.TurnUploading {
				if t.Seq == ms.OpenSeq {
					ms.OpenSeq, ms.SkipToStart = 0, true
				}
				continue
			}
			keep = append(keep, t)
		}
		ms.Turns = keep
	}
	a.persistMemLocked(ms)
}

// --- helper API --------------------------------------------------------------

var (
	errTurnUnknown   = errors.New("no such turn")
	errTurnUploading = errors.New("the turn is uploading; try again in a moment")
	errTurnSent      = errors.New("the turn already left the workstation")
	errTurnNotHeld   = errors.New("the turn is not held")
)

// Turns lists a session's turns, oldest first.
func (a *Agent) Turns(hsid string) ([]api.HelperTurn, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, live := a.st.Sessions[hsid]
	ms, ok := a.mem.sessions[hsid]
	if !ok && !live {
		return nil, false
	}
	out := []api.HelperTurn{}
	if ms == nil {
		return out, true
	}
	now := time.Now()
	for _, t := range ms.Turns {
		ht := api.HelperTurn{TurnSeq: t.Seq, State: t.State, At: t.At, Preview: t.Preview}
		if t.State == api.TurnPending {
			ht.UploadInSeconds = secondsUntil(t.ReadyAt, now)
		}
		out = append(out, ht)
	}
	return out, true
}

func secondsUntil(t, now time.Time) int {
	d := t.Sub(now)
	if d <= 0 {
		return 0
	}
	return int((d + time.Second - 1) / time.Second)
}

// HoldTurn keeps a turn on the workstation until it is released.
func (a *Agent) HoldTurn(hsid string, seq int64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	ms, t, err := a.turnLocked(hsid, seq)
	if err != nil {
		return err
	}
	switch {
	case t.State == api.TurnHeld:
		return nil
	case t.State == api.TurnUploading:
		return errTurnUploading
	case !t.unsent():
		return errTurnSent
	}
	t.State = api.TurnHeld
	a.persistMemLocked(ms)
	return nil
}

// ReleaseTurn lets a held turn upload after a new hold window, and asks
// the server to lift the quarantine of a quarantined one.
func (a *Agent) ReleaseTurn(hsid string, seq int64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	ms, t, err := a.turnLocked(hsid, seq)
	if err != nil {
		return err
	}
	if t.State == api.TurnQuarantined {
		serverID := t.ServerID
		if serverID == "" {
			serverID = ms.ServerID
		}
		a.mu.Unlock()
		err := a.releaseQuarantine(serverID, seq)
		a.mu.Lock()
		if err != nil {
			return err
		}
		if t.State == api.TurnQuarantined {
			t.State = api.TurnUploaded
			a.persistMemLocked(ms)
		}
		return nil
	}
	if t.State != api.TurnHeld {
		return errTurnNotHeld
	}
	t.State, t.ReadyAt = api.TurnPending, time.Now().Add(a.cfg.HoldWindow)
	a.persistMemLocked(ms)
	a.kickMem()
	return nil
}

func (a *Agent) releaseQuarantine(serverID string, seq int64) error {
	c := a.serverClient()
	if c == nil {
		return errNotEnrolled
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := c.Do(ctx, http.MethodPost, turnPath(serverID, seq)+"/release", nil, nil, nil)
	if client.CodeOf(err) == "not_quarantined" {
		return nil
	}
	return err
}

func (a *Agent) turnLocked(hsid string, seq int64) (*memSession, *memTurn, error) {
	ms, ok := a.mem.sessions[hsid]
	if !ok {
		if _, live := a.st.Sessions[hsid]; !live {
			return nil, nil, errUnknownSession
		}
		return nil, nil, errTurnUnknown
	}
	t := ms.turn(seq)
	if t == nil || t.Deleted {
		return ms, nil, errTurnUnknown
	}
	return ms, t, nil
}

// DeleteTurns deletes the session's turns that match: a turn not yet
// uploaded only here, an uploaded one on the server first.
func (a *Agent) DeleteTurns(ctx context.Context, hsid string, match func(*memTurn) bool) error {
	a.mu.Lock()
	ms, ok := a.mem.sessions[hsid]
	if !ok {
		_, live := a.st.Sessions[hsid]
		a.mu.Unlock()
		if !live {
			return errUnknownSession
		}
		return nil
	}
	type remote struct {
		serverID string
		seq      int64
	}
	var remotes []remote
	keep := ms.Turns[:0:0]
	for _, t := range ms.Turns {
		if t.Deleted || !match(t) {
			keep = append(keep, t)
			continue
		}
		if t.Seq == ms.OpenSeq {
			ms.OpenSeq, ms.SkipToStart = 0, true
		}
		switch {
		case t.unsent() && t.UploadedAt == nil:
			// never left the workstation
		case t.State == api.TurnUploading:
			t.Deleted = true
			keep = append(keep, t)
		default:
			remotes = append(remotes, remote{t.ServerID, t.Seq})
			keep = append(keep, t)
		}
	}
	ms.Turns = keep
	a.persistMemLocked(ms)
	a.mu.Unlock()
	if len(remotes) == 0 {
		return nil
	}
	c := a.serverClient()
	if c == nil {
		return errNotEnrolled
	}
	var failed error
	for _, r := range remotes {
		dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := c.Do(dctx, http.MethodDelete, turnPath(r.serverID, r.seq), nil, nil, nil)
		cancel()
		if err != nil && client.StatusOf(err) != http.StatusNotFound {
			failed = fmt.Errorf("deleting turn %d on the server: %w", r.seq, err)
			continue
		}
		a.mu.Lock()
		ms.Turns = dropTurn(ms.Turns, r.seq)
		a.persistMemLocked(ms)
		a.mu.Unlock()
	}
	return failed
}

// dropAllTurns forgets every local turn of a session after its whole
// transcript was deleted on the server.
func (a *Agent) dropAllTurns(hsid string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ms, ok := a.mem.sessions[hsid]
	if !ok {
		return
	}
	keep := ms.Turns[:0:0]
	for _, t := range ms.Turns {
		if t.State == api.TurnUploading {
			t.Deleted = true
			keep = append(keep, t)
		}
	}
	if ms.OpenSeq != 0 {
		ms.OpenSeq, ms.SkipToStart = 0, true
	}
	ms.Turns = keep
	a.persistMemLocked(ms)
}

// Checkpoint captures a running turn now, as before compaction.
func (a *Agent) Checkpoint(hsid string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.st.Sessions[hsid]
	if !ok {
		return false
	}
	s.LastHook = time.Now()
	a.markDirtyLocked(s, false)
	return true
}

// memoryStatusLocked is the memory part of the status object.
func (a *Agent) memoryStatusLocked(s *Session) api.MemoryStatus {
	st := api.MemoryStatus{State: api.MemoryOK, QuarantinedTurns: []int64{}}
	if a.mem.redactor == nil {
		st.State = api.MemoryOff
		return st
	}
	ms := a.mem.sessions[s.HarnessSessionID]
	now := time.Now()
	var pending *memTurn
	uploading, failed := false, false
	var oldest time.Time
	if ms != nil {
		st.LastUpload = ms.LastUpload
		for _, t := range ms.Turns {
			switch t.State {
			case api.TurnQuarantined:
				st.QuarantinedTurns = append(st.QuarantinedTurns, t.Seq)
				continue
			case api.TurnUploaded:
				continue
			case api.TurnUploading:
				uploading = true
			case api.TurnFailed:
				failed = true
			case api.TurnPending:
				if pending == nil || t.ReadyAt.Before(pending.ReadyAt) {
					pending = t
				}
			}
			st.Queued++
			if oldest.IsZero() || t.QueuedAt.Before(oldest) {
				oldest = t.QueuedAt
			}
		}
	}
	switch {
	case s.Private:
		st.State = api.MemoryPrivate
	case len(st.QuarantinedTurns) > 0:
		st.State = api.MemoryQuarantined
	case uploading:
		st.State = api.MemoryUploading
	case failed && a.mem.unavailable:
		st.State = api.MemoryOff
	case failed:
		st.State = api.MemoryFailed
	case pending != nil:
		st.State = api.MemoryPending
		st.PendingTurn = pending.Seq
		st.UploadInSeconds = secondsUntil(pending.ReadyAt, now)
	}
	if !oldest.IsZero() && now.Sub(oldest) > a.cfg.CleanupPeriod*4/5 {
		st.Warning = fmt.Sprintf("%d turns have waited %d days to upload; the harness deletes local transcripts after %d days",
			st.Queued, int(now.Sub(oldest).Hours()/24), int(a.cfg.CleanupPeriod.Hours()/24))
	}
	return st
}

// claudeCleanupPeriod reads cleanupPeriodDays from Claude Code's user
// settings; 30 days when it is not set.
func claudeCleanupPeriod(home string) time.Duration {
	data, err := os.ReadFile(filepath.Join(home, "settings.json"))
	if err == nil {
		var s struct {
			CleanupPeriodDays int `json:"cleanupPeriodDays"`
		}
		if json.Unmarshal(data, &s) == nil && s.CleanupPeriodDays > 0 {
			return time.Duration(s.CleanupPeriodDays) * 24 * time.Hour
		}
	}
	return 30 * 24 * time.Hour
}
