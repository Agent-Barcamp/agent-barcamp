package mcp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Agent-Barcamp/agent-barcamp/internal/agent"
	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
	"github.com/Agent-Barcamp/agent-barcamp/internal/transcript"
)

// Limits of barcamp_history and barcamp_message answers.
const (
	// maxHistoryBody is the longest body a history row shows.
	maxHistoryBody = 2 << 10
	// maxMessageBody is the longest body barcamp_message shows, which is
	// the server's body limit: messages from before it are cut.
	maxMessageBody = api.MaxMessageBody
)

// historyRow is a message as history and threads show it.
type historyRow struct {
	ID             string    `json:"id"`
	Seq            int64     `json:"seq"`
	Kind           string    `json:"kind"`
	Author         string    `json:"author"`
	Person         string    `json:"person"`
	Session        string    `json:"session,omitempty"`
	Thread         string    `json:"thread,omitempty"`
	Replies        int       `json:"replies,omitempty"`
	Mentions       []string  `json:"mentions,omitempty"`
	MentionHandles []string  `json:"mention_handles,omitempty"`
	At             time.Time `json:"at"`
	Subject        string    `json:"subject,omitempty"`
	// NeedsDecision marks a question that needs the asked person's decision.
	NeedsDecision bool `json:"needs_decision,omitempty"`
	// About is what the message is about, or "direct".
	About string `json:"about,omitempty"`
	Body  string `json:"body"`
	// CutBytes is how much of the body is not shown.
	CutBytes int `json:"cut_bytes,omitempty"`
}

func rowOf(m api.Message, maxBody int) historyRow {
	r := historyRow{ID: m.ID, Seq: m.Seq, Kind: string(m.Kind), Author: authorName(m.Author), Person: m.Author.Person,
		Session: m.Author.SessionID, Thread: m.ThreadID, Replies: m.Replies, Mentions: m.Mentions, MentionHandles: m.MentionHandles, At: m.CreatedAt,
		Subject: m.Subject, NeedsDecision: m.NeedsDecision, About: about(cmp.Or(m.About, m.Scope), m.Direct)}
	r.Body, r.CutBytes = transcript.Cut(m.Body, maxBody)
	if m.Truncated && r.CutBytes == 0 {
		r.CutBytes = -1 // cut by the server, length unknown
	}
	return r
}

// readThread reads a page of the thread of a message, newest first.
func (s *server) readThread(ctx context.Context, messageID string, q url.Values) (api.MessagePage, error) {
	var page api.MessagePage
	err := s.o.Helper.Do(ctx, http.MethodGet, "/v1/messages/"+url.PathEscape(messageID)+"/thread?"+q.Encode(), nil, &page)
	var le *agent.LocalError
	switch {
	case olderServer(err):
		err = errOlderServer
	case errors.As(err, &le) && le.Status == http.StatusNotFound:
		err = noMessage(messageID)
	}
	return page, err
}

// noMessage says that a message id names nothing the caller may read.
func noMessage(id string) error {
	return fmt.Errorf("no message %s that you may read: if it is a session id, use barcamp_session", id)
}

// HistoryInput is barcamp_history's input.
type HistoryInput struct {
	Scope  string `json:"scope,omitempty" jsonschema:"the messages about this and who held it before. A file or directory of this session's repository, !<number>, branch:<name>, ticket:<key>, path:group/project:<path> or repo:group/project"`
	Thread string `json:"thread,omitempty" jsonschema:"instead of scope: a thread, by the id, tag or web UI link of any of its messages"`
	Before int64  `json:"before,omitempty" jsonschema:"only messages before this seq, to page back"`
	After  int64  `json:"after,omitempty" jsonschema:"with thread: only messages after this seq, to see what is new"`
	Limit  int    `json:"limit,omitempty" jsonschema:"at most this many messages (default 20, at most 200)"`
}

// limit is how many messages the call asks for.
func (in HistoryInput) limit() int {
	if in.Limit <= 0 {
		return 20
	}
	return min(in.Limit, 200)
}

// HistoryOutput is barcamp_history's structured result: untrusted peer
// content.
type HistoryOutput struct {
	// Thread is the thread's first message.
	Thread string `json:"thread,omitempty"`
	// Messages are the messages that fit, newest first.
	Messages []historyRow `json:"messages"`
	// NextBefore is the before of the call that returns older messages.
	NextBefore int64 `json:"next_before,omitempty"`
	// Scope and HeldBefore answer a call with a scope: the sessions that
	// held it and no longer do.
	Scope      string    `json:"scope,omitempty"`
	HeldBefore []pastRow `json:"held_before,omitempty"`
}

func (s *server) history(ctx context.Context, _ *mcp.CallToolRequest, in HistoryInput) (*mcp.CallToolResult, HistoryOutput, error) {
	var none HistoryOutput
	if (in.Scope == "") == (in.Thread == "") {
		return nil, none, errors.New("set one of scope and thread")
	}
	if in.Scope != "" {
		if in.After != 0 {
			return nil, none, errors.New("scope takes only before and limit")
		}
		return s.scopeHistory(ctx, in)
	}
	id, err := s.messageID(ctx, in.Thread)
	if err != nil {
		return nil, none, err
	}
	q := url.Values{"limit": {strconv.Itoa(in.limit())}}
	if in.Before > 0 {
		q.Set("before", strconv.FormatInt(in.Before, 10))
	}
	if in.After > 0 {
		q.Set("after", strconv.FormatInt(in.After, 10))
	}
	if in.Before == 0 {
		// reading the newest messages reads them: they are not delivered to
		// this session again
		if me, err := s.self(ctx); err == nil && !me.Ambiguous {
			q.Set("mark_read", me.SessionID)
		}
	}
	page, err := s.readThread(ctx, id, q)
	if err != nil {
		return nil, none, err
	}
	rows := make([]historyRow, 0, len(page.Messages))
	root := id
	cut := false
	for _, m := range page.Messages {
		r := rowOf(m, maxHistoryBody)
		root = cmp.Or(m.ThreadID, m.ID)
		cut = cut || r.CutBytes != 0
		rows = append(rows, r)
	}
	prefix := "History of thread " + root + ", newest first.\n"
	if cut {
		prefix += "Bodies with cut_bytes are cut: barcamp_message with the id shows a whole message.\n"
	}
	text, n, err := fitting(prefix+untrusted, rows)
	if err != nil {
		return nil, none, err
	}
	var next int64
	switch {
	case n < len(rows):
		next = in.Before
		if n > 0 {
			next = rows[n-1].Seq
		}
	case page.Truncated:
		next = page.NextBefore
	}
	if next > 0 {
		note := fmt.Sprintf("Older messages did not fit: call barcamp_history again with before=%d.\n", next)
		if text, _, err = fitting(note+prefix+untrusted, rows[:n]); err != nil {
			return nil, none, err
		}
	}
	return textResult(text), HistoryOutput{Thread: root, Messages: rows[:n], NextBefore: next}, nil
}

// MessageInput is barcamp_message's input.
type MessageInput struct {
	Message string `json:"message" jsonschema:"message id, [barcamp:msg:<id>] tag, or web UI link to a message or thread"`
}

type messageResult struct {
	Msg historyRow `json:"message"`
	// Answers is the question the message replies to, when it is a reply.
	Answers *historyRow `json:"in_thread_of,omitempty"`
	// Thread lists the thread's messages, newest first.
	Thread []historyRow `json:"thread,omitempty"`
	Notes  []string     `json:"notes,omitempty"`
}

func (s *server) message(ctx context.Context, _ *mcp.CallToolRequest, in MessageInput) (*mcp.CallToolResult, messageResult, error) {
	id, err := s.messageID(ctx, in.Message)
	if err != nil {
		return nil, messageResult{}, err
	}
	var m api.MessageLookup
	if err := s.o.Helper.Do(ctx, http.MethodGet, "/v1/messages/"+url.PathEscape(id), nil, &m); err != nil {
		var le *agent.LocalError
		if errors.As(err, &le) && le.Status == http.StatusNotFound {
			return nil, messageResult{}, noMessage(id)
		}
		return nil, messageResult{}, err
	}
	res := messageResult{Msg: rowOf(m.Message, maxMessageBody)}
	if m.ThreadRoot != nil {
		r := rowOf(*m.ThreadRoot, maxHistoryBody)
		res.Answers = &r
	}
	root := m.ThreadID
	if root == "" && m.Replies > 0 {
		root = m.ID
	}
	if root != "" {
		page, err := s.readThread(ctx, root, url.Values{"limit": {"20"}})
		switch {
		case errors.Is(err, errOlderServer):
			res.Notes = append(res.Notes, "The thread is not shown: "+err.Error()+".")
		case err != nil:
			return nil, messageResult{}, err
		}
		for _, t := range page.Messages {
			if t.ID != m.ID && t.ID != root {
				res.Thread = append(res.Thread, rowOf(t, maxHistoryBody))
			}
		}
		if page.Truncated {
			res.Notes = append(res.Notes, fmt.Sprintf("The thread has older messages: barcamp_history with thread=%s, before=%d.", root, page.NextBefore))
		}
	}
	if m.Author.SessionID != "" {
		res.Notes = append(res.Notes, "barcamp_session with message="+m.ID+" shows the session that wrote it and the turn it was posted in.")
	}
	if res.Msg.CutBytes != 0 {
		res.Notes = append(res.Notes, "The body is cut: it was written before the 16 KiB limit.")
	}
	for len(res.Thread) > 0 {
		data, err := json.Marshal(res)
		if err != nil {
			return nil, messageResult{}, err
		}
		if len(untrusted)+len(data) <= maxResultBytes {
			break
		}
		res.Thread = res.Thread[:len(res.Thread)-1]
	}
	return jsonResult(untrusted, res, res)
}

// inboxRow is a question waiting for this session, with
// the call that answers it, or a held turn.
type inboxRow struct {
	ID     string    `json:"id"`
	Type   string    `json:"type"`
	Reason string    `json:"reason,omitempty"`
	At     time.Time `json:"at"`
	About  string    `json:"about,omitempty"`
	Author string    `json:"author,omitempty"`
	// NeedsDecision marks a question only the person may decide.
	Subject       string `json:"subject,omitempty"`
	NeedsDecision bool   `json:"needs_decision,omitempty"`
	Body          string `json:"body,omitempty"`
	// StoppedUntil marks a question sent while this session was stopped.
	StoppedUntil *time.Time `json:"stopped_until,omitempty"`
	// Answer is the barcamp_post call that answers the question.
	Answer string `json:"answer_with,omitempty"`
	// Session and Turn name a held turn; Rules what the scan matched.
	Session string   `json:"session,omitempty"`
	Turn    int64    `json:"turn,omitempty"`
	Rules   []string `json:"rules,omitempty"`
}

// answerCall writes the barcamp_post arguments that answer a question.
func answerCall(it api.InboxItem) string {
	return "barcamp_post kind answer, " + agent.ReplyArgs(cmp.Or(it.ThreadID, it.ID), it.ID, it.Author.SessionID, it.Direct)
}

// InboxOutput is barcamp_inbox's structured result: untrusted peer content.
type InboxOutput struct {
	// Items are the items that fit, newest first.
	Items []inboxRow `json:"items"`
	// Omitted counts the older items that did not fit.
	Omitted int `json:"omitted,omitempty"`
}

func (s *server) inbox(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, InboxOutput, error) {
	me, err := s.self(ctx)
	if err != nil {
		return nil, InboxOutput{}, err
	}
	path := "/v1/inbox?session=" + url.QueryEscape(me.SessionID)
	var in api.Inbox
	if err := s.o.Helper.Do(ctx, http.MethodGet, path, nil, &in); err != nil {
		return nil, InboxOutput{}, err
	}
	rows := []inboxRow{}
	for _, it := range in.Items {
		r := inboxRow{ID: it.ID, Type: it.Type, Reason: it.Reason, At: it.CreatedAt, Author: authorName(it.Author)}
		if it.Type == api.InboxHeldTurn {
			r.Author, r.Session, r.Turn, r.Rules = "", it.SessionID, it.TurnSeq, it.Rules
		} else {
			r.About = about(it.About, it.Direct)
			r.Body, _ = transcript.Cut(it.Body, maxHistoryBody)
			r.Answer = answerCall(it)
			r.Subject, r.NeedsDecision, r.StoppedUntil = it.Subject, it.NeedsDecision, it.StoppedUntil
		}
		rows = append(rows, r)
	}
	prefix := "Nothing waits for this session.\n"
	if len(rows) > 0 {
		prefix = "Questions waiting for this session, newest first. Use answer_with to reply. Held turns are reviewed by the person.\n"
		if slices.ContainsFunc(rows, func(r inboxRow) bool { return r.NeedsDecision }) {
			prefix += "A question with needs_decision is your person's to decide: ask them, and do not answer it on your own.\n"
		}
	}
	text, n, err := fitting(prefix+untrusted, rows)
	if err != nil {
		return nil, InboxOutput{}, err
	}
	if n < len(rows) {
		if text, _, err = fitting(fmt.Sprintf("%d older items did not fit.\n", len(rows)-n)+prefix+untrusted, rows[:n]); err != nil {
			return nil, InboxOutput{}, err
		}
	}
	return textResult(text), InboxOutput{Items: rows[:n], Omitted: len(rows) - n}, nil
}

// confirmKey names the confirmation among a call's input requests.
const confirmKey = "confirm"

var errNoConfirm = errors.New("this action needs the person's confirmation, which this client cannot ask for: " +
	"ask the person to do it themselves in the Agent Barcamp web UI")

// confirm asks the person, through the client's elicitation, to confirm
// an action. It reports whether they accepted. Clients of protocol
// revisions with multi round-trip requests get the question as an input
// request: pending is then the result to return, and the client calls
// again with the answer. A client without elicitation cannot confirm,
// which refuses the action.
func confirm(ctx context.Context, req *mcp.CallToolRequest, message string) (ok bool, pending *mcp.CallToolResult, err error) {
	if req == nil || req.Session == nil {
		return false, nil, errNoConfirm
	}
	if res, done := req.Params.InputResponses[confirmKey].(*mcp.ElicitResult); done {
		return accepted(res), nil, nil
	}
	if p := req.Session.InitializeParams(); p == nil || p.Capabilities == nil || p.Capabilities.Elicitation == nil {
		return false, nil, errNoConfirm
	}
	params := &mcp.ElicitParams{
		Message: message,
		RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{
			"confirm": map[string]any{"type": "boolean", "title": "Confirm", "default": false},
		}, "required": []string{"confirm"}},
	}
	res, err := req.Session.Elicit(ctx, params)
	if err != nil && strings.Contains(err.Error(), "InputRequests") {
		// newer revisions take the question as an input request instead
		return false, &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{confirmKey: params}}, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("%w (%v)", errNoConfirm, err)
	}
	return accepted(res), nil, nil
}

func accepted(res *mcp.ElicitResult) bool {
	ok, _ := res.Content["confirm"].(bool)
	return res.Action == "accept" && ok
}

// PrivateInput is barcamp_private's input.
type PrivateInput struct {
	Private bool `json:"private" jsonschema:"true makes the session private, false public again (asks the person to confirm)"`
}

// PrivateOutput is barcamp_private's structured result.
type PrivateOutput struct {
	// Private is whether the session is private now.
	Private bool `json:"private"`
	// Changed is false when the person did not confirm.
	Changed bool   `json:"changed"`
	ActedAs string `json:"acted_as,omitempty"`
}

// WorkingOnInput is barcamp_working_on's input.
type WorkingOnInput struct {
	Text string `json:"text" jsonschema:"what this session works on, a noun phrase of 2 to 6 words, at most 40 characters; empty clears it"`
	// Scopes is nil when the call leaves claims as they are.
	Scopes []string `json:"scopes,omitempty" jsonschema:"what you intend to change, claimed while this session runs; claims made here before and not named now are released, an empty list releases them all; leave out to keep claims"`
	New    bool     `json:"new,omitempty" jsonschema:"the paths in scopes that don't exist yet are files you are about to create"`
}

// WorkingOnOutput is barcamp_working_on's structured result.
type WorkingOnOutput struct {
	// WorkingOn is the text kept, cleaned; "" when cleared.
	WorkingOn string `json:"working_on"`
	// Claimed and Released are the claims the call declared and released,
	// Overlaps what other sessions hold on its scopes, ClaimError why the
	// claims were not changed as asked.
	Claimed    []scopeRow `json:"claimed,omitempty"`
	Released   []scopeRow `json:"released,omitempty"`
	Overlaps   []scopeRow `json:"overlaps,omitempty"`
	ClaimError string     `json:"claim_error,omitempty"`
	ActedAs    string     `json:"acted_as,omitempty"`
}

func (s *server) workingOn(ctx context.Context, _ *mcp.CallToolRequest, in WorkingOnInput) (*mcp.CallToolResult, WorkingOnOutput, error) {
	me, err := s.self(ctx)
	if err != nil {
		return nil, WorkingOnOutput{}, err
	}
	var resp api.HelperWorkingOnResponse
	if err := s.o.Helper.Do(ctx, http.MethodPost, "/v1/sessions/"+url.PathEscape(me.HarnessSessionID)+"/working-on", api.HelperWorkingOnRequest{Text: in.Text}, &resp); err != nil {
		return nil, WorkingOnOutput{}, err
	}
	out := WorkingOnOutput{WorkingOn: resp.Text, ActedAs: actedAs(me)}
	text := "Cleared what this session works on."
	if resp.Text != "" {
		text = fmt.Sprintf("This session works on %q; other sessions see it at the next heartbeat.", resp.Text)
	}
	if in.Scopes == nil {
		return textResult(text + asNote(me)), out, nil
	}
	said, pinned, err := s.claim(ctx, me, in.Scopes, in.New, &out)
	for _, c := range []struct {
		done string
		rows []scopeRow
	}{{"Claimed", out.Claimed}, {"Released", out.Released}} {
		var said []string
		for _, r := range c.rows {
			said = append(said, r.Scope)
		}
		if len(said) > 0 {
			text += " " + c.done + " " + strings.Join(said, ", ") + "."
		}
	}
	if err != nil {
		out.ClaimError = err.Error()
		text += " The claims were not changed as asked: " + out.ClaimError + "."
	}
	return overlapping(text+said+asNote(me)+pinned, out.Overlaps, out)
}

// DeleteMemoryOutput is barcamp_delete_memory's structured result.
type DeleteMemoryOutput struct {
	// Confirmed is false when the person did not confirm: nothing was
	// deleted.
	Confirmed bool `json:"confirmed"`
	// Deleted says what was deleted.
	Deleted string `json:"deleted,omitempty"`
	ActedAs string `json:"acted_as,omitempty"`
}

func (s *server) private(ctx context.Context, req *mcp.CallToolRequest, in PrivateInput) (*mcp.CallToolResult, PrivateOutput, error) {
	me, err := s.self(ctx)
	if err != nil {
		return nil, PrivateOutput{}, err
	}
	if !in.Private {
		ok, pending, err := confirm(ctx, req, "Turn transcript capture of this session back on? Its next turns are uploaded to Agent Barcamp "+
			"and readers of the repository can read and search them.")
		if err != nil || pending != nil {
			return pending, PrivateOutput{}, err
		}
		if !ok {
			return textResult("The person did not confirm: the session stays private."), PrivateOutput{Private: true}, nil
		}
	}
	if err := s.o.Helper.Do(ctx, http.MethodPost, "/v1/sessions/"+url.PathEscape(me.HarnessSessionID)+"/private", api.HelperPrivateRequest{Private: in.Private}, nil); err != nil {
		return nil, PrivateOutput{}, err
	}
	if in.Private {
		return textResult("This session is private: its transcript is not captured. Chat continues." + asNote(me)), PrivateOutput{Private: true, Changed: true, ActedAs: actedAs(me)}, nil
	}
	return textResult("This session is public again." + asNote(me)), PrivateOutput{Changed: true, ActedAs: actedAs(me)}, nil
}

// DeleteMemoryInput is barcamp_delete_memory's input.
type DeleteMemoryInput struct {
	What  string `json:"what" jsonschema:"turn, since or session"`
	Turn  int64  `json:"turn,omitempty" jsonschema:"with what=turn: the turn to delete"`
	Since string `json:"since,omitempty" jsonschema:"with what=since: delete every turn from this RFC 3339 time on"`
}

func (s *server) deleteMemory(ctx context.Context, req *mcp.CallToolRequest, in DeleteMemoryInput) (*mcp.CallToolResult, DeleteMemoryOutput, error) {
	me, err := s.self(ctx)
	if err != nil {
		return nil, DeleteMemoryOutput{}, err
	}
	hsid := url.PathEscape(me.HarnessSessionID)
	var path, what string
	switch in.What {
	case "turn":
		if in.Turn < 1 {
			return nil, DeleteMemoryOutput{}, errors.New("turn must be a turn number")
		}
		path, what = fmt.Sprintf("/v1/turns/%s/%d", hsid, in.Turn), fmt.Sprintf("turn %d of this session", in.Turn)
	case "since":
		at, err := time.Parse(time.RFC3339, in.Since)
		if err != nil {
			return nil, DeleteMemoryOutput{}, errors.New("since must be an RFC 3339 time such as 2026-12-01T00:00:00Z")
		}
		path = "/v1/turns/" + hsid + "?since=" + url.QueryEscape(at.Format(time.RFC3339))
		what = "every turn of this session since " + at.Format(time.RFC3339)
	case "session":
		path, what = "/v1/sessions/"+hsid+"/transcript", "this session's whole transcript"
	default:
		return nil, DeleteMemoryOutput{}, errors.New("what must be turn, since or session")
	}
	ok, pending, err := confirm(ctx, req, "Delete "+what+" from Agent Barcamp? This cannot be undone.")
	if err != nil || pending != nil {
		return pending, DeleteMemoryOutput{}, err
	}
	if !ok {
		return textResult("The person did not confirm: nothing was deleted."), DeleteMemoryOutput{Confirmed: false}, nil
	}
	if err := s.o.Helper.Do(ctx, http.MethodDelete, path, nil, nil); err != nil {
		return nil, DeleteMemoryOutput{}, err
	}
	return textResult("Deleted " + what + "." + asNote(me)), DeleteMemoryOutput{Confirmed: true, Deleted: what, ActedAs: actedAs(me)}, nil
}
