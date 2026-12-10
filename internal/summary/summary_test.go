package summary

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOpenAI(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer k" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"model":"m-1","choices":[{"message":{"role":"assistant","content":" A summary. "}}],"usage":{"total_tokens":42}}`))
	}))
	defer srv.Close()
	o, err := NewOpenAI(OpenAIConfig{BaseURL: srv.URL + "/v1/", Model: "m", APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := o.Summarize(context.Background(), "user: fix the build")
	if err != nil || res.Text != "A summary." || res.Tokens != 42 || res.Model != "m-1" {
		t.Fatalf("%+v %v", res, err)
	}
	msgs := got["messages"].([]any)
	if got["model"] != "m" || len(msgs) != 2 || !strings.Contains(msgs[1].(map[string]any)["content"].(string), "fix the build") {
		t.Fatalf("request %+v", got)
	}

	o, _ = NewOpenAI(OpenAIConfig{BaseURL: srv.URL + "/v1", Model: "m", APIKey: "wrong"})
	if _, err := o.Summarize(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("error %v", err)
	}
	if _, err := NewOpenAI(OpenAIConfig{Model: "m"}); err == nil {
		t.Fatal("missing base URL accepted")
	}
}
