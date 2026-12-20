package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/verkstaddev/trellis/internal/llm"
)

func TestOpenAIChatRequestShape(t *testing.T) {
	var got map[string]any
	var auth, contentType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %q", r.URL.Path)
		}
		auth = r.Header.Get("Authorization")
		contentType = r.Header.Get("Content-Type")
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Errorf("request body is not JSON: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"model":"gpt-test",
			"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_9","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}]},"finish_reason":"tool_calls"}],
			"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}
		}`)
	}))
	defer srv.Close()

	p := NewOpenAI(srv.URL+"/v1", "sk-test-1234567890")
	resp, err := p.Chat(context.Background(), llm.Request{
		Model: "gpt-test", MaxTokens: 100, Temperature: 0.5,
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "sys"},
			{Role: llm.RoleUser, Content: "read a.txt"},
			{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "call_1", Name: "read_file", Arguments: `{"path":"a.txt"}`}}},
			{Role: llm.RoleTool, Content: "hello", ToolCallID: "call_1", Name: "read_file"},
		},
		Tools: []llm.ToolSpec{{Name: "read_file", Description: "read", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer sk-test-1234567890" {
		t.Errorf("auth header = %q", auth)
	}
	if contentType != "application/json" {
		t.Errorf("content type = %q", contentType)
	}
	if got["model"] != "gpt-test" || got["stream"] != nil && got["stream"] != false {
		t.Errorf("model/stream = %v / %v", got["model"], got["stream"])
	}
	if got["max_tokens"].(float64) != 100 || got["temperature"].(float64) != 0.5 {
		t.Errorf("max_tokens/temperature = %v / %v", got["max_tokens"], got["temperature"])
	}
	tools, _ := got["tools"].([]any)
	if len(tools) != 1 || got["tool_choice"] != "auto" {
		t.Errorf("tools = %v, tool_choice = %v", tools, got["tool_choice"])
	}
	msgs, _ := got["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("messages = %d, want 4", len(msgs))
	}
	asst := msgs[2].(map[string]any)
	tcs, _ := asst["tool_calls"].([]any)
	if len(tcs) != 1 {
		t.Fatalf("assistant tool_calls missing: %v", asst)
	}
	tc := tcs[0].(map[string]any)
	fn := tc["function"].(map[string]any)
	if fn["name"] != "read_file" || tc["type"] != "function" || tc["id"] != "call_1" {
		t.Errorf("tool call shape = %v", tc)
	}
	toolMsg := msgs[3].(map[string]any)
	if toolMsg["role"] != "tool" || toolMsg["tool_call_id"] != "call_1" || toolMsg["content"] != "hello" {
		t.Errorf("tool message shape = %v", toolMsg)
	}
	if resp.Message.Content != "" || len(resp.Message.ToolCalls) != 1 {
		t.Fatalf("response message = %+v", resp.Message)
	}
	if resp.Message.ToolCalls[0].Name != "read_file" || resp.Message.ToolCalls[0].Arguments != `{"path":"a.txt"}` {
		t.Errorf("tool call = %+v", resp.Message.ToolCalls[0])
	}
	if resp.Usage.PromptTokens != 11 || resp.Usage.CompletionTokens != 7 || resp.Usage.TotalTokens != 18 {
		t.Errorf("usage = %+v", resp.Usage)
	}
	if resp.FinishReason != "tool_calls" || resp.Model != "gpt-test" {
		t.Errorf("finish/model = %q / %q", resp.FinishReason, resp.Model)
	}
	if p.Name() != "openai" {
		t.Errorf("Name = %q", p.Name())
	}
}

func TestOpenAIChatPlainText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"hello there"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	p := NewOpenAI(srv.URL, "")
	resp, err := p.Chat(context.Background(), llm.Request{Model: "m", Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Message.Content != "hello there" || resp.Message.Role != llm.RoleAssistant {
		t.Fatalf("resp = %+v", resp.Message)
	}
	if resp.Model != "m" {
		t.Errorf("fallback model = %q", resp.Model)
	}
}

func TestOpenAIEndpointVariants(t *testing.T) {
	cases := []struct {
		base, want string
	}{
		{"http://x.test", "http://x.test/chat/completions"},
		{"http://x.test/", "http://x.test/chat/completions"},
		{"http://x.test/v1", "http://x.test/v1/chat/completions"},
		{"http://x.test/v1/chat/completions", "http://x.test/v1/chat/completions"},
	}
	for _, tc := range cases {
		if got := NewOpenAI(tc.base, "").endpoint(); got != tc.want {
			t.Errorf("endpoint(%q) = %q, want %q", tc.base, got, tc.want)
		}
	}
	if got := NewOpenAI("", "").BaseURL; got != "https://api.openai.com/v1" {
		t.Errorf("default base = %q", got)
	}
}

func TestOpenAIErrors(t *testing.T) {
	cases := []struct {
		name, body string
		status     int
		want       string
	}{
		{"json error", `{"error":{"message":"bad model","type":"invalid_request"}}`, 400, "bad model"},
		{"plain error", `upstream exploded`, 500, "upstream exploded"},
		{"no choices", `{"choices":[]}`, 200, "no choices"},
		{"malformed", `{not json`, 200, "decode response"},
		{"error object in 200", `{"error":{"message":"quota exceeded"}}`, 200, "quota exceeded"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			p := NewOpenAI(srv.URL, "k")
			_, err := p.Chat(context.Background(), llm.Request{Model: "m"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
			_, serr := p.Stream(context.Background(), llm.Request{Model: "m"}, func(llm.Delta) {})
			if serr == nil {
				t.Fatal("stream should also fail")
			}
		})
	}
}

func TestOpenAIStream(t *testing.T) {
	chunks := []string{
		`{"model":"gpt-s","choices":[{"delta":{"role":"assistant","content":"Hel"}}]}`,
		`{"model":"gpt-s","choices":[{"delta":{"content":"lo "}}]}`,
		`{"model":"gpt-s","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"read_","arguments":"{\"pa"}}]}}]}`,
		`{"model":"gpt-s","choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"file","arguments":"th\":\"x\"}"}}]}}]}`,
		`{"model":"gpt-s","choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","function":{"name":"list_dir","arguments":"{}"}}]}}]}`,
		`{"model":"gpt-s","choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":9,"total_tokens":14}}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		if body["stream"] != true {
			t.Errorf("stream flag = %v", body["stream"])
		}
		opts, _ := body["stream_options"].(map[string]any)
		if opts == nil || opts["include_usage"] != true {
			t.Errorf("stream_options = %v", body["stream_options"])
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		for _, c := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", c)
			if fl != nil {
				fl.Flush()
			}
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		if fl != nil {
			fl.Flush()
		}
	}))
	defer srv.Close()
	p := NewOpenAI(srv.URL, "k")
	var mu sync.Mutex
	var deltas []string
	done := 0
	resp, err := p.Stream(context.Background(), llm.Request{Model: "gpt-s"}, func(d llm.Delta) {
		mu.Lock()
		defer mu.Unlock()
		if d.Done {
			done++
		}
		if d.Text != "" {
			deltas = append(deltas, d.Text)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(deltas, "") != "Hello " {
		t.Errorf("deltas = %q", deltas)
	}
	if done != 1 {
		t.Errorf("done sent %d times, want 1", done)
	}
	if resp.Message.Content != "Hello " {
		t.Errorf("content = %q", resp.Message.Content)
	}
	if len(resp.Message.ToolCalls) != 2 {
		t.Fatalf("tool calls = %+v", resp.Message.ToolCalls)
	}
	if resp.Message.ToolCalls[0].ID != "call_a" || resp.Message.ToolCalls[0].Name != "read_file" || resp.Message.ToolCalls[0].Arguments != `{"path":"x"}` {
		t.Errorf("first tool call = %+v", resp.Message.ToolCalls[0])
	}
	if resp.Message.ToolCalls[1].ID != "call_b" || resp.Message.ToolCalls[1].Name != "list_dir" {
		t.Errorf("second tool call = %+v", resp.Message.ToolCalls[1])
	}
	if resp.Usage.TotalTokens != 14 || resp.FinishReason != "tool_calls" || resp.Model != "gpt-s" {
		t.Errorf("usage/finish/model = %+v / %q / %q", resp.Usage, resp.FinishReason, resp.Model)
	}
}

func TestOpenAIStreamErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data: {not json}\n\n")
	}))
	defer srv.Close()
	p := NewOpenAI(srv.URL, "k")
	if _, err := p.Stream(context.Background(), llm.Request{Model: "m"}, func(llm.Delta) {}); err == nil || !strings.Contains(err.Error(), "decode stream chunk") {
		t.Fatalf("bad chunk error = %v", err)
	}

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data: {\"error\":{\"message\":\"stream broke\"}}\n\n")
	}))
	defer srv2.Close()
	p2 := NewOpenAI(srv2.URL, "k")
	if _, err := p2.Stream(context.Background(), llm.Request{Model: "m"}, func(llm.Delta) {}); err == nil || !strings.Contains(err.Error(), "stream broke") {
		t.Fatalf("stream error object = %v", err)
	}
}

func TestOpenAIStreamCancellation(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"one\"}}]}\n\n")
		if fl != nil {
			fl.Flush()
		}
		close(started)
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	p := NewOpenAI(srv.URL, "k")
	errc := make(chan error, 1)
	go func() {
		_, err := p.Stream(ctx, llm.Request{Model: "m"}, func(d llm.Delta) {
			if d.Text == "one" {
				cancel()
			}
		})
		errc <- err
	}()
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("cancelled stream returned nil error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not stop after cancel")
	}
	<-started
}

func TestOpenAIRequestWithoutToolsOrTemperature(t *testing.T) {
	api := toAPIRequest(llm.Request{Model: "m", Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}})
	if api.ToolChoice != "" || len(api.Tools) != 0 {
		t.Errorf("empty tools should not set tool_choice: %+v", api)
	}
	if api.Temperature != nil {
		t.Errorf("zero temperature should be omitted, got %v", *api.Temperature)
	}
	api2 := toAPIRequest(llm.Request{Model: "m", Tools: []llm.ToolSpec{{Name: "t", Description: "d"}}})
	if len(api2.Tools) != 1 || string(api2.Tools[0].Function.Parameters) != `{"type":"object","properties":{}}` {
		t.Errorf("empty schema should get a default: %+v", api2.Tools)
	}
}
