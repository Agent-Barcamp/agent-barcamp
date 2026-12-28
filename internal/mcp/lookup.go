package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/transcript"
)

// Limits that keep barcamp_search and barcamp_session answers small
// enough for an agent's context.
const (
	// maxResultBytes caps one answer, framing included.
	maxResultBytes = 16 << 10
	// maxSnippet is the longest search snippet in runes.
	maxSnippet = 300
	// defaultHits and maxHits are barcamp_search's default and largest limit.
	defaultHits, maxHits = 10, 50
	// indexPage is the most turns one turn index lists.
	indexPage = 50
	// maxTurns is the most turns whose content one answer shows.
	maxTurns = 5
	// maxPartBytes caps a prompt, text or thinking part, and a tool output
	// of an opened chunk; maxOutputBytes other tool outputs.
	maxPartBytes   = 4 << 10
	maxOutputBytes = 1 << 10
	// chunkContext is how much of a part before an opened chunk is shown
	// when the chunk starts inside the part.
	chunkContext = 1 << 10
	// searchWindow is the default time window of barcamp_search: monthly
	// partitions are only skipped when a search is bounded in time.
	searchWindow = 90 * 24 * time.Hour
)

// optionalRead runs a helper GET whose 403 and 404 mean "not readable".
func optionalRead(err error) (bool, error) {
	var le *agent.LocalError
	if errors.As(err, &le) && (le.Status == http.StatusNotFound || le.Status == http.StatusForbidden) {
		return false, nil
	}
	return err == nil, err
}

// roomNames maps the ids of the rooms the caller may read to kind:key.
func (s *server) roomNames(ctx context.Context) map[string]string {
	var rooms []api.Room
	names := map[string]string{}
	if s.o.Helper.Do(ctx, http.MethodGet, "/v1/rooms?scope=all", nil, &rooms) == nil {
		for _, r := range rooms {
			names[r.ID] = roomName(r)
		}
	}
	return names
}

func nameOr(names map[string]string, id string) string {
	if n, ok := names[id]; ok {
		return n
	}
	return id
}

// fitting marshals as many of rows as fit into maxResultBytes after prefix
// and reports how many did.
func fitting[T any](prefix string, rows []T) (string, int, error) {
	for n := len(rows); ; n-- {
		data, err := json.Marshal(rows[:n])
		if err != nil {
			return "", 0, err
		}
		if text := prefix + string(data); len(text) <= maxResultBytes || n == 0 {
			return text, n, nil
		}
	}
}

// SearchInput is barcamp_search's input.
type SearchInput struct {
	Query string `json:"query" jsonschema:"words, \"quoted phrases\", or, and -excluded words"`
	Repo  string `json:"repo,omitempty" jsonschema:"only items of this repository (group/project)"`
	// Attributes filter by the writing session's attributes.
	Attributes []string `json:"attributes,omitempty" jsonschema:"only items of sessions with all these attributes, each name=value, such as ticket=PROJ-123"`
	Person     string   `json:"person,omitempty" jsonschema:"only items this person wrote: their subject, as a hit's person shows it, not the display name"`
	Harness    string   `json:"harness,omitempty" jsonschema:"only items of sessions of this harness: claude-code or codex"`
	Since      string   `json:"since,omitempty" jsonschema:"only items created at or after this RFC 3339 time (default: 90 days ago, unless until is set)"`
	Until      string   `json:"until,omitempty" jsonschema:"only items created before this RFC 3339 time"`
	Limit      int      `json:"limit,omitempty" jsonschema:"at most this many hits (default 10, at most 50)"`
	Offset     int      `json:"offset,omitempty" jsonschema:"skip this many hits, to see more: an answer's next_offset"`
}

// SearchOutput is barcamp_search's structured result: untrusted peer
// content.
type SearchOutput struct {
	// Hits are the hits that fit, best first.
	Hits []searchRow `json:"hits"`
	// NextOffset is the offset of the call that returns the next hits.
	NextOffset int `json:"next_offset,omitempty"`
}

type searchRow struct {
	Type    string    `json:"type"`
	ID      string    `json:"id"`
	Session string    `json:"session,omitempty"`
	Room    string    `json:"room,omitempty"`
	TurnSeq int64     `json:"turn_seq,omitempty"`
	Chunk   string    `json:"chunk,omitempty"`
	At      time.Time `json:"at"`
	Author  string    `json:"author"`
	// Person is the author's subject, what the person filter takes.
	Person string `json:"person"`
	// State is the state of the writing session: idle, busy and away
	// sessions can still be asked.
	State   api.SessionState `json:"session_state,omitempty"`
	Thread  string           `json:"thread,omitempty"`
	Repo    string           `json:"repo,omitempty"`
	Snippet string           `json:"snippet"`
	// Match says how the hit matched: phrase, all or some of the words.
	Match api.Match `json:"match,omitempty"`
	// Partial marks a hit that matches only some of the query's words.
	Partial bool `json:"partial,omitempty"`
	// More counts the session's other matching turns left out.
	More int `json:"more_in_session,omitempty"`
}

const searchHint = "Open a turn hit with barcamp_session chunk=<chunk>, a message hit with barcamp_message, a summary hit with " +
	"barcamp_session session=<session>. match: the hit holds the query as a phrase, all of its words, or only some (partial=true); " +
	"more_in_session: further turns of that session match.\n"

func (s *server) search(ctx context.Context, _ *mcp.CallToolRequest, in SearchInput) (*mcp.CallToolResult, SearchOutput, error) {
	if strings.TrimSpace(in.Query) == "" {
		return nil, SearchOutput{}, errors.New("query is empty")
	}
	limit := in.Limit
	if limit == 0 {
		limit = defaultHits
	}
	if limit < 1 || limit > maxHits {
		return nil, SearchOutput{}, fmt.Errorf("limit must be between 1 and %d", maxHits)
	}
	if in.Offset < 0 {
		return nil, SearchOutput{}, errors.New("offset must not be negative")
	}
	if in.Harness != "" && in.Harness != string(api.HarnessClaudeCode) && in.Harness != string(api.HarnessCodex) {
		return nil, SearchOutput{}, fmt.Errorf("harness must be claude-code or codex, not %q", in.Harness)
	}
	q := url.Values{"q": {in.Query}, "limit": {strconv.Itoa(limit)}, "format": {"page"}}
	if in.Offset > 0 {
		q.Set("offset", strconv.Itoa(in.Offset))
	}
	if _, err := api.ParseAttributeFilters(in.Attributes); err != nil {
		return nil, SearchOutput{}, err
	}
	for _, a := range in.Attributes {
		q.Add("attribute", a)
	}
	var window string
	if in.Since == "" && in.Until == "" {
		since := s.o.Now().Add(-searchWindow).UTC().Format(time.RFC3339)
		q.Set("since", since)
		window = "Searched items since " + since + " (the default window); pass since to search further back.\n"
	}
	// The server logs searches to measure search, except those of private
	// sessions, which it recognizes by the session.
	if hs, err := s.self(ctx); err == nil && !hs.Ambiguous {
		q.Set("session", hs.SessionID)
	}
	for k, v := range map[string]string{"repo": in.Repo, "person": in.Person, "harness": in.Harness, "since": in.Since, "until": in.Until} {
		if v == "" {
			continue
		}
		if k == "since" || k == "until" {
			if _, err := time.Parse(time.RFC3339, v); err != nil {
				return nil, SearchOutput{}, fmt.Errorf("%s must be an RFC 3339 time such as 2026-12-01T00:00:00Z", k)
			}
		}
		q.Set(k, v)
	}
	var raw json.RawMessage
	if err := s.o.Helper.Do(ctx, http.MethodGet, "/v1/search?"+q.Encode(), nil, &raw); err != nil {
		return nil, SearchOutput{}, err
	}
	// helpers of older servers answer with a bare list
	var page api.SearchPage
	if strings.HasPrefix(strings.TrimSpace(string(raw)), "[") {
		if err := json.Unmarshal(raw, &page.Hits); err != nil {
			return nil, SearchOutput{}, err
		}
	} else if err := json.Unmarshal(raw, &page); err != nil {
		return nil, SearchOutput{}, err
	}
	hits := page.Hits
	names := map[string]string{}
	if len(hits) > 0 {
		names = s.roomNames(ctx)
	}
	rows := make([]searchRow, 0, len(hits))
	for _, h := range hits {
		row := searchRow{Type: h.Type, ID: h.ID, Session: h.SessionID, TurnSeq: h.TurnSeq, Chunk: h.Chunk, At: h.At,
			Author: authorName(h.Owner), Person: h.Owner.Person, State: h.SessionState, Thread: h.ThreadID, Repo: h.Repo,
			Snippet: snippet(h.Snippet), Match: h.Match, Partial: h.Partial, More: h.MoreInSession}
		if h.RoomID != "" {
			row.Room = nameOr(names, h.RoomID)
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 && (in.Person != "" || len(in.Attributes) > 0 || in.Repo != "") {
		window += "No hits with these filters. person takes a subject (a hit's person field), not a display name; " +
			"repo takes group/project; try again without a filter to see the values.\n"
	}
	prefix := window + searchHint + untrusted
	text, n, err := fitting(prefix, rows)
	if err != nil {
		return nil, SearchOutput{}, err
	}
	out := SearchOutput{Hits: rows[:n], NextOffset: page.NextOffset}
	switch {
	case n < len(rows):
		out.NextOffset = in.Offset + n
		text, _, err = fitting(fmt.Sprintf("%d more hits did not fit: call again with offset=%d, narrow the search or lower the limit.\n",
			len(rows)-n, out.NextOffset)+prefix, rows[:n])
	case out.NextOffset > 0:
		text, _, err = fitting(fmt.Sprintf("More hits follow: call again with offset=%d.\n", out.NextOffset)+prefix, rows)
	}
	if err != nil {
		return nil, SearchOutput{}, err
	}
	return textResult(text), out, nil
}

// snippet puts a search snippet on one line and cuts it to maxSnippet runes
// around its first match.
func snippet(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= maxSnippet {
		return s
	}
	match := 0
	if i := strings.Index(s, "**"); i > 0 {
		match = utf8.RuneCountInString(s[:i])
	}
	// room for an ellipsis on both sides
	width := maxSnippet - 2
	start := max(0, min(match-width/3, len(r)-width))
	end := min(len(r), start+width)
	out := string(r[start:end])
	if start > 0 {
		out = "…" + out
	}
	if end < len(r) {
		out += "…"
	}
	return out
}

// SessionInput is barcamp_session's input; an answer's "next" holds the
// input of the call that returns the rest.
type SessionInput struct {
	Session           string `json:"session,omitempty" jsonschema:"session id or web UI link; set session, message or chunk"`
	Chunk             string `json:"chunk,omitempty" jsonschema:"a turn search hit's chunk: shows the turn from just before where the hit matched, tool outputs included"`
	Message           string `json:"message,omitempty" jsonschema:"message id or web UI link: looks up the session that wrote it and the turn it was posted in"`
	FromTurn          int64  `json:"from_turn,omitempty" jsonschema:"first turn listed, or shown with turns (default 1, or the message's turn)"`
	Turns             int    `json:"turns,omitempty" jsonschema:"show the content of this many turns from from_turn (at most 5); without it only the turn index is listed"`
	Offset            int    `json:"offset,omitempty" jsonschema:"with turns: skip this many parts of the first turn, to continue a cut answer"`
	PartOffset        int    `json:"part_offset,omitempty" jsonschema:"with turns: start the first shown part at this byte, to read the rest of a cut part"`
	IncludeToolOutput bool   `json:"include_tool_output,omitempty" jsonschema:"with turns: also show tool outputs, each cut to 1 KiB"`
	IncludeToolInput  bool   `json:"include_tool_input,omitempty" jsonschema:"with turns: show tool calls with their whole arguments (such as an edit's old and new text), each cut to 4 KiB, instead of one line"`
	Tail              bool   `json:"tail,omitempty" jsonschema:"with turns: show the end of cut tool outputs instead of the start (logs fail at the end)"`
	IncludeSubagents  bool   `json:"include_subagents,omitempty" jsonschema:"with turns: show the parts of subagents instead of one line per subagent"`
}

// args writes the input as the arguments of a call.
func (in *SessionInput) args() string {
	s := fmt.Sprintf("session=%s, from_turn=%d", in.Session, in.FromTurn)
	if in.Turns > 0 {
		s += fmt.Sprintf(", turns=%d", in.Turns)
	}
	if in.Offset > 0 {
		s += fmt.Sprintf(", offset=%d", in.Offset)
	}
	if in.PartOffset > 0 {
		s += fmt.Sprintf(", part_offset=%d", in.PartOffset)
	}
	if in.IncludeToolOutput {
		s += ", include_tool_output=true"
	}
	if in.IncludeToolInput {
		s += ", include_tool_input=true"
	}
	if in.IncludeSubagents {
		s += ", include_subagents=true"
	}
	return s
}

type messageRef struct {
	ID        string    `json:"id"`
	Room      string    `json:"room"`
	CreatedAt time.Time `json:"created_at"`
	// Turn is the session's turn the message was posted in, when one of
	// the uploaded turns covers its time.
	Turn int64 `json:"turn,omitempty"`
}

type partView struct {
	// N is the part's position in its turn, the offset of a call that
	// starts with it.
	N    int    `json:"n"`
	Kind string `json:"kind"`
	// Subagent names the subagent of the part, or of a "subagent" line
	// that stands for all its parts in the turn.
	Subagent string `json:"subagent,omitempty"`
	Text     string `json:"text"`
	// FromByte is where Text starts in the part, CutBytes how much of it
	// follows Text and is not shown.
	FromByte int `json:"from_byte,omitempty"`
	CutBytes int `json:"cut_bytes,omitempty"`
	// Rest is the call that shows the rest of a cut part.
	Rest *SessionInput `json:"rest,omitempty"`
}

type turnView struct {
	TurnSeq            int64      `json:"turn_seq"`
	Start              time.Time  `json:"start,omitzero"`
	Parts              []partView `json:"parts"`
	OmittedToolOutputs int        `json:"omitted_tool_outputs,omitempty"`
}

// sessionHeader is the part of a session an answer repeats: who, where,
// what state, and its attributes as name=value.
type sessionHeader struct {
	Handle     string           `json:"session_handle,omitempty"`
	ID         string           `json:"id"`
	Name       string           `json:"name"`
	Person     string           `json:"person"`
	Ticket     string           `json:"ticket,omitempty"`
	Harness    api.Harness      `json:"harness,omitempty"`
	Repo       string           `json:"repo,omitempty"`
	State      api.SessionState `json:"state"`
	Private    bool             `json:"private,omitempty"`
	StartedAt  time.Time        `json:"started_at"`
	EndedAt    *time.Time       `json:"ended_at,omitempty"`
	Attributes []string         `json:"attributes,omitempty"`
}

func headerOf(s api.Session) sessionHeader {
	ticket := api.Ticket(s.Attributes)
	h := sessionHeader{ID: s.ID, Handle: s.SessionHandle, Name: api.Subtitle(s.SessionName, ticket), Person: s.Owner.Person, Ticket: ticket, Harness: s.Harness, Repo: s.Repo, State: s.State,
		Private: s.Private, StartedAt: s.StartedAt, EndedAt: s.EndedAt}
	for _, a := range s.Attributes {
		h.Attributes = append(h.Attributes, a.Name+"="+a.Value)
	}
	return h
}

type sessionResult struct {
	Session    sessionHeader        `json:"session"`
	Message    *messageRef          `json:"message,omitempty"`
	Summary    string               `json:"summary,omitempty"`
	Transcript bool                 `json:"transcript_readable"`
	Index      []transcript.Outline `json:"turn_index,omitempty"`
	Turns      []turnView           `json:"turns,omitempty"`
	Next       *SessionInput        `json:"next,omitempty"`
	Notes      []string             `json:"notes,omitempty"`
}

func (r *sessionResult) text() (string, error) {
	data, err := json.Marshal(r)
	return untrusted + string(data), err
}

// fits reports whether the answer is within maxResultBytes.
func (r *sessionResult) fits() bool {
	text, err := r.text()
	return err == nil && len(text) <= maxResultBytes
}

func (s *server) lookupSession(ctx context.Context, _ *mcp.CallToolRequest, in SessionInput) (*mcp.CallToolResult, sessionResult, error) {
	if err := s.sessionLinks(ctx, &in); err != nil {
		return nil, sessionResult{}, err
	}
	if in.Chunk != "" {
		if err := in.openChunk(); err != nil {
			return nil, sessionResult{}, err
		}
	}
	if (in.Session == "") == (in.Message == "") {
		return nil, sessionResult{}, errors.New("set exactly one of session, message and chunk")
	}
	if in.Turns < 0 || in.Turns > maxTurns {
		return nil, sessionResult{}, fmt.Errorf("turns must be between 0 and %d", maxTurns)
	}
	if in.Turns == 0 && (in.Offset != 0 || in.PartOffset != 0 || in.IncludeToolOutput || in.IncludeSubagents || in.IncludeToolInput || in.Tail) {
		return nil, sessionResult{}, errors.New("offset, part_offset, include_tool_output, include_tool_input, include_subagents and tail need turns")
	}
	if in.Offset < 0 || in.PartOffset < 0 || in.FromTurn < 0 {
		return nil, sessionResult{}, errors.New("from_turn, offset and part_offset must not be negative")
	}
	var res sessionResult
	id := in.Session
	if in.Message != "" {
		ref, sessionID, err := s.lookupMessage(ctx, in.Message)
		if err != nil {
			return nil, sessionResult{}, err
		}
		res.Message, id = ref, sessionID
	}
	base := "/v1/sessions/" + url.PathEscape(id)
	var sess api.Session
	if err := s.o.Helper.Do(ctx, http.MethodGet, base, nil, &sess); err != nil {
		var le *agent.LocalError
		if errors.As(err, &le) && le.Status == http.StatusNotFound && in.Message == "" {
			var m api.Message
			if s.o.Helper.Do(ctx, http.MethodGet, "/v1/messages/"+url.PathEscape(id), nil, &m) == nil {
				return nil, sessionResult{}, fmt.Errorf("%s is a message, not a session: show it with barcamp_message, or its session with message=%s", id, id)
			}
			return nil, sessionResult{}, fmt.Errorf("no session %s that you may read", id)
		}
		return nil, sessionResult{}, err
	}
	res.Session = headerOf(sess)
	var sum api.Summary
	ok, err := optionalRead(s.o.Helper.Do(ctx, http.MethodGet, base+"/summary", nil, &sum))
	if err != nil {
		return nil, sessionResult{}, err
	}
	if ok {
		res.Summary, _ = transcript.Cut(sum.Text, maxPartBytes)
	}
	from := in.FromTurn
	if from == 0 {
		from = 1
		if res.Message != nil && res.Message.Turn > 0 {
			from = res.Message.Turn
		}
	}
	limit := indexPage
	if in.Turns > 0 {
		limit = in.Turns
	}
	var turns []api.Turn
	q := url.Values{"from": {strconv.FormatInt(from, 10)}, "limit": {strconv.Itoa(limit + 1)}}
	if in.Chunk != "" {
		// tells the server that a search hit was opened
		q.Set("chunk", in.Chunk)
	}
	if res.Transcript, err = optionalRead(s.o.Helper.Do(ctx, http.MethodGet, base+"/turns?"+q.Encode(), nil, &turns)); err != nil {
		return nil, sessionResult{}, err
	}
	if res.Transcript {
		if in.Turns == 0 {
			res.index(turns)
		} else {
			res.content(turns, in)
		}
	}
	text, err := res.text()
	if err != nil {
		return nil, sessionResult{}, err
	}
	return textResult(text), res, nil
}

// openChunk turns a chunk into the call that shows its turn from the part
// before the chunk, or from shortly before the chunk when it starts inside
// a part, with tool outputs.
func (in *SessionInput) openChunk() error {
	if in.Session != "" || in.Message != "" || in.FromTurn != 0 || in.Turns != 0 || in.Offset != 0 || in.PartOffset != 0 {
		return errors.New("chunk takes no session, message, from_turn, turns, offset or part_offset")
	}
	ref, err := api.ParseChunkID(in.Chunk)
	if err != nil {
		return err
	}
	in.Session, in.FromTurn, in.Turns, in.IncludeToolOutput = ref.SessionID, ref.TurnSeq, 1, true
	in.Offset = max(ref.Part-1, 0)
	if ref.Byte > 0 {
		in.Offset, in.PartOffset = ref.Part, max(ref.Byte-chunkContext, 0)
	}
	return nil
}

// lookupMessage finds a message's room, author session and the turn it was
// posted in.
func (s *server) lookupMessage(ctx context.Context, id string) (*messageRef, string, error) {
	var m api.Message
	if err := s.o.Helper.Do(ctx, http.MethodGet, "/v1/messages/"+url.PathEscape(id), nil, &m); err != nil {
		return nil, "", err
	}
	if m.Author.SessionID == "" {
		return nil, "", fmt.Errorf("message %s was not written by an agent session but by %s as a person: read it with barcamp_message", id, m.Author.Person)
	}
	ref := &messageRef{ID: m.ID, Room: nameOr(s.roomNames(ctx), m.RoomID), CreatedAt: m.CreatedAt}
	var turns []api.Turn
	q := url.Values{"at": {m.CreatedAt.Format(time.RFC3339Nano)}, "limit": {"1"}}
	ok, err := optionalRead(s.o.Helper.Do(ctx, http.MethodGet, "/v1/sessions/"+url.PathEscape(m.Author.SessionID)+"/turns?"+q.Encode(), nil, &turns))
	if err != nil {
		return nil, "", err
	}
	if ok && len(turns) > 0 {
		ref.Turn = turns[0].TurnSeq
	}
	return ref, m.Author.SessionID, nil
}

// index lists the turns as outlines, as many as fit.
func (r *sessionResult) index(turns []api.Turn) {
	r.Notes = append(r.Notes, "Turn content is not shown. To read turns, call barcamp_session again with from_turn=<turn_seq> and turns=1 to 5.")
	shown := 0
	for _, t := range turns[:min(len(turns), indexPage)] {
		r.Index = append(r.Index, transcript.OutlineOf(t))
		if !r.fits() {
			r.Index = r.Index[:len(r.Index)-1]
			break
		}
		shown++
	}
	if shown < len(turns) {
		r.Next = &SessionInput{Session: r.Session.ID, FromTurn: turns[shown].TurnSeq}
		r.Notes = append(r.Notes, fmt.Sprintf("The index stops before turn %d: call barcamp_session with %s for the next turns.", turns[shown].TurnSeq, r.Next.args()))
	}
}

// leftOut counts what an answer's content left out.
type leftOut struct {
	toolOutputs, subagents int
	cut                    bool
}

// content shows the parts of up to in.Turns turns: prompts and text cut to
// maxPartBytes, tool calls as one line, a subagent as one line and tool
// outputs omitted unless asked for, until the answer is full; Next then
// continues where it stopped.
func (r *sessionResult) content(turns []api.Turn, in SessionInput) {
	shown := turns[:min(len(turns), in.Turns)]
	var left leftOut
	for i, t := range shown {
		r.Turns = append(r.Turns, turnView{TurnSeq: t.TurnSeq, Start: transcript.OutlineOf(t).Start, Parts: []partView{}})
		v := &r.Turns[len(r.Turns)-1]
		subagents := map[string]transcript.Subagent{}
		for _, sa := range transcript.SubagentsOf(t.Entries) {
			subagents[sa.ID] = sa
		}
		lined := map[string]bool{}
		for n, p := range transcript.Parts(t.Entries) {
			partOffset := 0
			if i == 0 {
				if n < in.Offset {
					// shown before: only remember a subagent's line
					if p.Subagent != "" {
						lined[p.Subagent] = true
					}
					continue
				}
				if n == in.Offset {
					partOffset = in.PartOffset
				}
			}
			pv, show := r.part(p, n, partOffset, in, &left, lined, subagents)
			if pv.CutBytes > 0 {
				rest := pv.FromByte + len(pv.Text)
				pv.Rest = &SessionInput{Session: r.Session.ID, FromTurn: t.TurnSeq, Turns: 1, Offset: n, PartOffset: rest,
					IncludeToolOutput: p.Kind == transcript.ToolOutput, IncludeToolInput: p.Kind == transcript.ToolCall}
			}
			if !show {
				if p.Kind == transcript.ToolOutput && !in.IncludeToolOutput && (p.Subagent == "" || in.IncludeSubagents) {
					v.OmittedToolOutputs++
				}
				continue
			}
			v.Parts = append(v.Parts, pv)
			if !r.fits() {
				v.Parts = v.Parts[:len(v.Parts)-1]
				r.Next = &SessionInput{Session: r.Session.ID, FromTurn: t.TurnSeq, Turns: in.Turns - i, Offset: n,
					IncludeToolOutput: in.IncludeToolOutput, IncludeSubagents: in.IncludeSubagents, IncludeToolInput: in.IncludeToolInput}
				r.Notes = append(r.Notes, fmt.Sprintf("This answer is full and stops at part %d of turn %d: call barcamp_session with %s for the rest.",
					n, t.TurnSeq, r.Next.args()))
				r.notes(left)
				return
			}
		}
	}
	if len(turns) > len(shown) {
		r.Next = &SessionInput{Session: r.Session.ID, FromTurn: turns[len(shown)].TurnSeq, Turns: in.Turns,
			IncludeToolOutput: in.IncludeToolOutput, IncludeSubagents: in.IncludeSubagents, IncludeToolInput: in.IncludeToolInput}
		r.Notes = append(r.Notes, "More turns follow: call barcamp_session with "+r.Next.args()+".")
	}
	r.notes(left)
}

// part renders part n of a turn starting at byte partOffset, or reports
// that it is not shown: an omitted tool output, or a part of a subagent
// that has its line already.
func (r *sessionResult) part(p transcript.Part, n, partOffset int, in SessionInput, left *leftOut,
	lined map[string]bool, subagents map[string]transcript.Subagent) (partView, bool) {
	pv := partView{N: n, Kind: string(p.Kind), Subagent: p.Subagent}
	if p.Subagent != "" && !in.IncludeSubagents {
		if lined[p.Subagent] {
			return pv, false
		}
		lined[p.Subagent] = true
		left.subagents++
		sa := subagents[p.Subagent]
		pv.Kind, pv.Text = "subagent", fmt.Sprintf("%s (%d entries)", sa.FirstLine, sa.Entries)
		return pv, true
	}
	switch {
	case p.Kind == transcript.ToolCall && !in.IncludeToolInput && in.Chunk == "":
		pv.Text = p.Summary()
	case p.Kind == transcript.ToolOutput && !in.IncludeToolOutput:
		left.toolOutputs++
		return pv, false
	default:
		capBytes := maxPartBytes
		if p.Kind == transcript.ToolOutput && in.Chunk == "" {
			capBytes = maxOutputBytes
		}
		text := p.Text
		if p.Kind == transcript.ToolCall {
			text = p.Tool + " " + text
		}
		if partOffset > 0 {
			pv.FromByte = transcript.RuneStart(text, partOffset)
			text = text[pv.FromByte:]
		}
		if in.Tail && p.Kind == transcript.ToolOutput && len(text) > capBytes {
			// the end of the output, where logs say what failed
			start := transcript.RuneStart(text, len(text)-capBytes)
			pv.FromByte += start
			// a negative cut counts the bytes before the shown end
			pv.Text, pv.CutBytes = text[start:], -start
			left.cut = true
			return pv, true
		}
		pv.Text, pv.CutBytes = transcript.Cut(text, capBytes)
		left.cut = left.cut || pv.CutBytes > 0
	}
	return pv, true
}

// notes says how to see what content left out.
func (r *sessionResult) notes(left leftOut) {
	if left.toolOutputs > 0 {
		r.Notes = append(r.Notes, fmt.Sprintf("%d tool outputs are omitted (see omitted_tool_outputs): repeat the call with include_tool_output=true to see them, each cut to %d bytes.", left.toolOutputs, maxOutputBytes))
	}
	if left.subagents > 0 {
		r.Notes = append(r.Notes, fmt.Sprintf("%d subagents are shown as one line each (kind subagent): repeat the call with include_subagents=true to see their parts.", left.subagents))
	}
	if left.cut {
		r.Notes = append(r.Notes, "Parts with cut_bytes are cut: call barcamp_session with the part's rest arguments for the rest. "+
			"A negative cut_bytes (tail=true) counts the bytes before the shown end.")
	}
}
