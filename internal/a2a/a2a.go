// Package a2a is a minimal client of the Agent2Agent (A2A) protocol's
// JSON-RPC binding: send a message, follow the task it starts, cancel it.
// It speaks A2A 1.0 (SendMessage, GetTask, CancelTask) and, for older
// agents, 0.3 (message/send, tasks/get, tasks/cancel).
package a2a

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
)

// Protocol is an A2A protocol version.
type Protocol string

// Supported protocol versions.
const (
	V1  Protocol = "1.0"
	V03 Protocol = "0.3"
)

// State is a task state, normalized across protocol versions to the 0.3
// spelling ("input-required"), which 1.0 writes as TASK_STATE_INPUT_REQUIRED.
type State string

// Task states.
const (
	StateSubmitted     State = "submitted"
	StateWorking       State = "working"
	StateInputRequired State = "input-required"
	StateAuthRequired  State = "auth-required"
	StateCompleted     State = "completed"
	StateFailed        State = "failed"
	StateCanceled      State = "canceled"
	StateRejected      State = "rejected"
	StateUnknown       State = "unknown"
)

// Terminal reports whether a task in this state will not change again.
func (s State) Terminal() bool {
	switch s {
	case StateCompleted, StateFailed, StateCanceled, StateRejected:
		return true
	}
	return false
}

// Paused reports whether the task waits for its client to give input or
// authorization.
func (s State) Paused() bool { return s == StateInputRequired || s == StateAuthRequired }

func normalizeState(s string) State {
	s = strings.ToLower(strings.TrimPrefix(s, "TASK_STATE_"))
	s = strings.ReplaceAll(s, "_", "-")
	switch st := State(s); st {
	case StateSubmitted, StateWorking, StateInputRequired, StateAuthRequired,
		StateCompleted, StateFailed, StateCanceled, StateRejected:
		return st
	}
	return StateUnknown
}

// Task is what an agent answered: a task, or a direct message, which counts
// as a completed task without an id.
type Task struct {
	ID        string
	ContextID string
	State     State
	// Text is the agent's answer: the text parts of the task's artifacts or,
	// without any, of its status message. Parts an agent marks as tool calls,
	// tool results or thoughts are left out.
	Text string
}

// Message is a text message from the client to an agent.
type Message struct {
	// ID identifies the message; an agent answers a message id it has seen
	// with the task it started for it, which makes retries safe.
	ID string
	// ContextID continues an earlier conversation; empty starts one.
	ContextID string
	Text      string
}

// RPCError is a JSON-RPC error answer.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("A2A error %d: %s", e.Code, e.Message) }

// HTTPError is a non-200 answer of the agent's endpoint.
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("A2A endpoint answered %d: %.200s", e.Status, e.Body)
}

// CodeTaskNotFound is the JSON-RPC error of an unknown task.
const CodeTaskNotFound = -32001

// Client calls one agent's A2A endpoint.
type Client struct {
	Endpoint string
	Protocol Protocol
	// Token returns the bearer token for each call; nil sends none.
	Token func() (string, error)
	// HTTP sends the calls; nil uses http.DefaultClient. Callers bound calls
	// with their contexts.
	HTTP *http.Client
	ids  atomic.Int64
}

// Send sends a message and returns the task it started, without waiting for
// the task to finish.
func (c *Client) Send(ctx context.Context, m Message) (Task, error) {
	var params any
	if c.Protocol == V03 {
		msg := map[string]any{
			"kind": "message", "messageId": m.ID, "role": "user",
			"parts": []map[string]any{{"kind": "text", "text": m.Text}},
		}
		if m.ContextID != "" {
			msg["contextId"] = m.ContextID
		}
		params = map[string]any{"message": msg, "configuration": map[string]any{
			"blocking": false, "acceptedOutputModes": []string{"text/plain"}}}
	} else {
		msg := map[string]any{"messageId": m.ID, "role": "ROLE_USER", "parts": []map[string]any{{"text": m.Text}}}
		if m.ContextID != "" {
			msg["contextId"] = m.ContextID
		}
		params = map[string]any{"message": msg, "configuration": map[string]any{
			"returnImmediately": true, "acceptedOutputModes": []string{"text/plain"}}}
	}
	var res sendResult
	if err := c.call(ctx, c.method("SendMessage", "message/send"), params, &res); err != nil {
		return Task{}, err
	}
	switch {
	case res.Task != nil:
		return res.Task.task(), nil
	case res.Message != nil:
		return Task{ContextID: res.Message.ContextID, State: StateCompleted, Text: res.Message.text()}, nil
	}
	return Task{}, errors.New("A2A answer holds neither a task nor a message")
}

// GetTask reads a task's current state.
func (c *Client) GetTask(ctx context.Context, id string) (Task, error) {
	var t wireTask
	if err := c.call(ctx, c.method("GetTask", "tasks/get"), map[string]any{"id": id}, &t); err != nil {
		return Task{}, err
	}
	return t.task(), nil
}

// CancelTask asks the agent to cancel a task.
func (c *Client) CancelTask(ctx context.Context, id string) error {
	return c.call(ctx, c.method("CancelTask", "tasks/cancel"), map[string]any{"id": id}, nil)
}

func (c *Client) method(v1, v03 string) string {
	if c.Protocol == V03 {
		return v03
	}
	return v1
}

func (c *Client) call(ctx context.Context, method string, params, out any) error {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": c.ids.Add(1), "method": method, "params": params})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.Protocol != V03 {
		// a 1.0 server reads a request without the header as 0.3
		req.Header.Set("A2A-Version", string(V1))
	}
	if c.Token != nil {
		token, err := c.Token()
		if err != nil {
			return err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return &HTTPError{Status: resp.StatusCode, Body: strings.TrimSpace(string(data))}
	}
	var rpc struct {
		Result json.RawMessage `json:"result"`
		Error  *RPCError       `json:"error"`
	}
	if err := json.Unmarshal(data, &rpc); err != nil {
		return fmt.Errorf("A2A %s: %w", method, err)
	}
	if rpc.Error != nil {
		return rpc.Error
	}
	if out == nil {
		return nil
	}
	if len(rpc.Result) == 0 {
		return fmt.Errorf("A2A %s: no result", method)
	}
	return json.Unmarshal(rpc.Result, out)
}

// Wire shapes of both versions. 1.0 wraps a send result in {"task": ...}
// or {"message": ...}; 0.3 returns the object with a "kind".

type wirePart struct {
	Text     *string        `json:"text"`
	Metadata map[string]any `json:"metadata"`
}

// hidden reports whether a part is a tool call, a tool result or a thought,
// as agents (kagent among them) mark them in the part's metadata.
func (p wirePart) hidden() bool {
	for k, v := range p.Metadata {
		switch {
		case strings.HasSuffix(k, "/part-type"):
			if s, _ := v.(string); s == "function_call" || s == "function_response" {
				return true
			}
		case strings.HasSuffix(k, "/thought"):
			if b, _ := v.(bool); b {
				return true
			}
		}
	}
	return false
}

func partsText(parts []wirePart) string {
	var texts []string
	for _, p := range parts {
		if p.Text != nil && !p.hidden() && strings.TrimSpace(*p.Text) != "" {
			texts = append(texts, *p.Text)
		}
	}
	return strings.TrimSpace(strings.Join(texts, "\n"))
}

type wireMessage struct {
	ContextID string     `json:"contextId"`
	Parts     []wirePart `json:"parts"`
}

func (m *wireMessage) text() string {
	if m == nil {
		return ""
	}
	return partsText(m.Parts)
}

type wireTask struct {
	ID        string `json:"id"`
	ContextID string `json:"contextId"`
	Status    struct {
		State   string       `json:"state"`
		Message *wireMessage `json:"message"`
	} `json:"status"`
	Artifacts []struct {
		Parts []wirePart `json:"parts"`
	} `json:"artifacts"`
}

func (t wireTask) task() Task {
	var texts []string
	for _, a := range t.Artifacts {
		if s := partsText(a.Parts); s != "" {
			texts = append(texts, s)
		}
	}
	text := strings.Join(texts, "\n")
	if text == "" {
		text = t.Status.Message.text()
	}
	return Task{ID: t.ID, ContextID: t.ContextID, State: normalizeState(t.Status.State), Text: text}
}

type sendResult struct {
	Task    *wireTask
	Message *wireMessage
}

func (r *sendResult) UnmarshalJSON(data []byte) error {
	var wrapped struct {
		Task    *wireTask    `json:"task"`
		Message *wireMessage `json:"message"`
		Kind    string       `json:"kind"`
	}
	if err := json.Unmarshal(data, &wrapped); err != nil {
		return err
	}
	switch {
	case wrapped.Task != nil || wrapped.Message != nil:
		r.Task, r.Message = wrapped.Task, wrapped.Message
	case wrapped.Kind == "task":
		r.Task = &wireTask{}
		return json.Unmarshal(data, r.Task)
	case wrapped.Kind == "message":
		r.Message = &wireMessage{}
		return json.Unmarshal(data, r.Message)
	}
	return nil
}
