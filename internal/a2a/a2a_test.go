package a2a

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// rpcServer answers every call with result (or rpcErr) and records the last
// request.
type rpcServer struct {
	result  string
	rpcErr  string
	method  string
	params  map[string]any
	header  http.Header
	httpErr int
}

func (s *rpcServer) start(t *testing.T) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		s.method, s.params, s.header = req.Method, req.Params, r.Header.Clone()
		if s.httpErr != 0 {
			http.Error(w, "busy", s.httpErr)
			return
		}
		id, _ := json.Marshal(req.ID)
		if s.rpcErr != "" {
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(id) + `,"error":` + s.rpcErr + `}`))
			return
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(id) + `,"result":` + s.result + `}`))
	}))
	t.Cleanup(ts.Close)
	return ts.URL
}

func TestSendV1(t *testing.T) {
	s := &rpcServer{result: `{"task":{"id":"t1","contextId":"c1","status":{"state":"TASK_STATE_WORKING"}}}`}
	c := &Client{Endpoint: s.start(t), Token: func() (string, error) { return "tok", nil }}
	task, err := c.Send(context.Background(), Message{ID: "m1", ContextID: "c0", Text: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if task.ID != "t1" || task.ContextID != "c1" || task.State != StateWorking {
		t.Fatalf("task %+v", task)
	}
	if s.method != "SendMessage" || s.header.Get("A2A-Version") != "1.0" || s.header.Get("Authorization") != "Bearer tok" {
		t.Errorf("request %s %v", s.method, s.header)
	}
	msg := s.params["message"].(map[string]any)
	if msg["role"] != "ROLE_USER" || msg["messageId"] != "m1" || msg["contextId"] != "c0" {
		t.Errorf("message %v", msg)
	}
	if part := msg["parts"].([]any)[0].(map[string]any); part["text"] != "hi" || part["kind"] != nil {
		t.Errorf("part %v", part)
	}
	if conf := s.params["configuration"].(map[string]any); conf["returnImmediately"] != true {
		t.Errorf("configuration %v", conf)
	}
}

func TestSendV03(t *testing.T) {
	s := &rpcServer{result: `{"kind":"task","id":"t1","contextId":"c1","status":{"state":"submitted"}}`}
	c := &Client{Endpoint: s.start(t), Protocol: V03}
	task, err := c.Send(context.Background(), Message{ID: "m1", Text: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if task.ID != "t1" || task.State != StateSubmitted {
		t.Fatalf("task %+v", task)
	}
	if s.method != "message/send" || s.header.Get("A2A-Version") != "" || s.header.Get("Authorization") != "" {
		t.Errorf("request %s %v", s.method, s.header)
	}
	msg := s.params["message"].(map[string]any)
	if msg["role"] != "user" || msg["contextId"] != nil {
		t.Errorf("message %v", msg)
	}
	if conf := s.params["configuration"].(map[string]any); conf["blocking"] != false {
		t.Errorf("configuration %v", conf)
	}

	s.result = `{"kind":"message","contextId":"c2","parts":[{"kind":"text","text":"direct answer"}]}`
	if task, err = c.Send(context.Background(), Message{ID: "m2", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	if task.State != StateCompleted || task.Text != "direct answer" || task.ContextID != "c2" {
		t.Fatalf("message answer %+v", task)
	}
}

func TestGetTaskText(t *testing.T) {
	s := &rpcServer{result: `{"id":"t1","contextId":"c1",
		"status":{"state":"TASK_STATE_COMPLETED","message":{"parts":[{"text":"status text"}]}},
		"artifacts":[
			{"parts":[{"text":"calling","metadata":{"kagent.dev/a2a/part-type":"function_call"}}]},
			{"parts":[{"text":"pondering","metadata":{"kagent.dev/a2a/thought":true}}]},
			{"parts":[{"text":"the answer"},{"data":{"x":1}}]},
			{"parts":[{"text":"continued"}]}]}`}
	c := &Client{Endpoint: s.start(t)}
	task, err := c.GetTask(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if task.State != StateCompleted || task.Text != "the answer\ncontinued" {
		t.Fatalf("task %+v", task)
	}
	if s.method != "GetTask" || s.params["id"] != "t1" {
		t.Errorf("request %s %v", s.method, s.params)
	}
	s.result = `{"id":"t1","status":{"state":"TASK_STATE_FAILED","message":{"parts":[{"text":"model quota"}]}}}`
	if task, _ = c.GetTask(context.Background(), "t1"); task.State != StateFailed || task.Text != "model quota" {
		t.Fatalf("failed task %+v", task)
	}
}

func TestErrors(t *testing.T) {
	s := &rpcServer{rpcErr: `{"code":-32001,"message":"task not found"}`}
	c := &Client{Endpoint: s.start(t)}
	err := c.CancelTask(context.Background(), "t1")
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != CodeTaskNotFound {
		t.Fatalf("got %v", err)
	}
	if s.method != "CancelTask" {
		t.Errorf("method %s", s.method)
	}
	s.rpcErr, s.httpErr = "", http.StatusServiceUnavailable
	var httpErr *HTTPError
	if _, err := c.GetTask(context.Background(), "t1"); !errors.As(err, &httpErr) || httpErr.Status != 503 {
		t.Fatalf("got %v", err)
	}
}

func TestStates(t *testing.T) {
	for in, want := range map[string]State{
		"TASK_STATE_INPUT_REQUIRED": StateInputRequired, "auth-required": StateAuthRequired,
		"TASK_STATE_CANCELED": StateCanceled, "": StateUnknown, "TASK_STATE_UNSPECIFIED": StateUnknown,
	} {
		if got := normalizeState(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	if !StateRejected.Terminal() || StateWorking.Terminal() || !StateInputRequired.Paused() {
		t.Error("state classes")
	}
}
