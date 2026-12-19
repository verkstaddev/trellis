package provider

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/auzzybuilds/trellis/internal/llm"
)

func TestMockQueue(t *testing.T) {
	m := NewQueued(Text("first"), ToolCall("read_file", `{"path":"a"}`), Text("third"))
	ctx := context.Background()
	r1, err := m.Chat(ctx, llm.Request{})
	if err != nil || r1.Message.Content != "first" {
		t.Fatalf("first = %+v, %v", r1, err)
	}
	r2, err := m.Chat(ctx, llm.Request{})
	if err != nil || len(r2.Message.ToolCalls) != 1 {
		t.Fatalf("second = %+v, %v", r2, err)
	}
	if r2.Message.ToolCalls[0].ID != "call_2_1" || r2.Message.ToolCalls[0].Name != "read_file" {
		t.Errorf("tool call id/name = %+v", r2.Message.ToolCalls[0])
	}
	if r2.FinishReason != "tool_calls" {
		t.Errorf("finish = %q", r2.FinishReason)
	}
	r3, err := m.Chat(ctx, llm.Request{})
	if err != nil || r3.Message.Content != "third" {
		t.Fatalf("third = %+v, %v", r3, err)
	}
	if m.CallCount() != 3 {
		t.Errorf("CallCount = %d", m.CallCount())
	}
	if m.Name() != "mock" {
		t.Errorf("Name = %q", m.Name())
	}
	reqs := m.Requests()
	if len(reqs) != 3 {
		t.Errorf("Requests = %d", len(reqs))
	}
}

func TestMockDefaultReplies(t *testing.T) {
	ctx := context.Background()
	m := NewMock()
	r, _ := m.Chat(ctx, llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "ping"}}})
	if r.Message.Content != "Mock reply: ping" {
		t.Errorf("default reply = %q", r.Message.Content)
	}
	r, _ = m.Chat(ctx, llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "x"}, {Role: llm.RoleTool, Content: "out"}}})
	if r.Message.Content != "Done." {
		t.Errorf("after tool = %q", r.Message.Content)
	}
	r, _ = m.Chat(ctx, llm.Request{Messages: []llm.Message{{Role: llm.RoleSystem, Content: SkillDraftMarker + " instructions"}, {Role: llm.RoleUser, Content: "task"}}})
	if r.Message.Content != "NONE" {
		t.Errorf("skill draft default = %q", r.Message.Content)
	}
	r, _ = m.Chat(ctx, llm.Request{Messages: []llm.Message{{Role: llm.RoleSystem, Content: MemoryReviewMarker}, {Role: llm.RoleUser, Content: "chat"}}})
	if r.Message.Content != "[]" {
		t.Errorf("memory review default = %q", r.Message.Content)
	}
	r, _ = m.Chat(ctx, llm.Request{})
	if !strings.Contains(r.Message.Content, "mock provider") {
		t.Errorf("empty request reply = %q", r.Message.Content)
	}
	if r.Usage.TotalTokens == 0 {
		t.Error("default usage should be estimated")
	}
}

func TestMockOnChat(t *testing.T) {
	m := NewMock()
	m.SetOnChat(func(req llm.Request, call int) (llm.Response, error) {
		if call == 2 {
			return llm.Response{}, errors.New("hook failed")
		}
		return Text("hook " + string(rune('0'+call))), nil
	})
	ctx := context.Background()
	r, err := m.Chat(ctx, llm.Request{})
	if err != nil || r.Message.Content != "hook 1" {
		t.Fatalf("call 1 = %+v, %v", r, err)
	}
	if _, err := m.Chat(ctx, llm.Request{}); err == nil || !strings.Contains(err.Error(), "hook failed") {
		t.Fatalf("call 2 error = %v", err)
	}
}

func TestMockStreaming(t *testing.T) {
	m := NewQueued(Text("abcdefghijkl"))
	m.SetChunkSize(4)
	var got []string
	done := false
	resp, err := m.Stream(context.Background(), llm.Request{}, func(d llm.Delta) {
		if d.Done {
			done = true
		}
		if d.Text != "" {
			got = append(got, d.Text)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, "") != "abcdefghijkl" {
		t.Errorf("deltas = %q", got)
	}
	if len(got) != 3 {
		t.Errorf("expected 3 chunks, got %d: %q", len(got), got)
	}
	if !done {
		t.Error("Done delta not sent")
	}
	if resp.Message.Content != "abcdefghijkl" {
		t.Errorf("final content = %q", resp.Message.Content)
	}
	// Stream with nil callback behaves like Chat.
	m.Enqueue(Text("no callback"))
	resp, err = m.Stream(context.Background(), llm.Request{}, nil)
	if err != nil || resp.Message.Content != "no callback" {
		t.Fatalf("nil callback = %+v, %v", resp, err)
	}
}

func TestMockStreamCancellation(t *testing.T) {
	m := NewQueued(Text("a long streamed message that should stop"))
	m.SetChunkSize(2)
	ctx, cancel := context.WithCancel(context.Background())
	count := 0
	_, err := m.Stream(ctx, llm.Request{}, func(d llm.Delta) {
		count++
		if count == 2 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestMockHangOnCall(t *testing.T) {
	m := NewMock()
	m.HangOnCall(1)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := m.Chat(ctx, llm.Request{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("HangOnCall did not respect the context")
	}
}

func TestMockRequestIsolation(t *testing.T) {
	m := NewQueued(Text("ok"))
	msgs := []llm.Message{{Role: llm.RoleUser, Content: "x"}}
	_, _ = m.Chat(context.Background(), llm.Request{Messages: msgs, Tools: []llm.ToolSpec{{Name: "t"}}})
	msgs[0].Content = "mutated"
	reqs := m.Requests()
	if reqs[0].Messages[0].Content != "x" {
		t.Error("stored request shares memory with caller")
	}
	reqs[0].Messages[0].Content = "changed"
	if m.Requests()[0].Messages[0].Content != "x" {
		t.Error("Requests() does not return a copy")
	}
}

func TestToolJSON(t *testing.T) {
	r := ToolJSON("write_file", map[string]string{"path": "a.txt", "content": "hi"})
	if len(r.Message.ToolCalls) != 1 || r.Message.ToolCalls[0].Name != "write_file" {
		t.Fatalf("ToolJSON = %+v", r)
	}
	var args map[string]string
	if err := json.Unmarshal([]byte(r.Message.ToolCalls[0].Arguments), &args); err != nil {
		t.Fatal(err)
	}
	if args["path"] != "a.txt" || args["content"] != "hi" {
		t.Errorf("args = %v", args)
	}
	m := NewQueued(r)
	resp, _ := m.Chat(context.Background(), llm.Request{})
	if resp.Message.ToolCalls[0].ID == "" || resp.Message.ToolCalls[0].Arguments == "" {
		t.Errorf("normalize did not fill defaults: %+v", resp.Message.ToolCalls[0])
	}
}

func TestScriptNext(t *testing.T) {
	script, err := ParseScript([]byte(`{
		"scenarios":[
			{"name":"make","match":"make a file, create file","steps":[
				{"tool_calls":[{"name":"write_file","arguments":{"path":"a.txt","content":"hi"}}]},
				{"text":"done it"}
			],"skill":"---\nname: make-file\ndescription: Make a file\nkeywords: make, file\nversion: 1\n---\n\n# Make\n1. Write the file.\n","memory":"[{\"kind\":\"work\",\"key\":\"project\",\"content\":\"uses files\"}]"}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	// First step: no assistant messages yet.
	r, ok := script.Next(llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "Please create file a.txt"}}})
	if !ok || len(r.Message.ToolCalls) != 1 || r.Message.ToolCalls[0].Name != "write_file" {
		t.Fatalf("step 0 = %+v, %v", r, ok)
	}
	if r.Message.ToolCalls[0].Arguments != `{"path":"a.txt","content":"hi"}` {
		t.Errorf("arguments = %q", r.Message.ToolCalls[0].Arguments)
	}
	// Second step: one assistant message follows the user message.
	r, ok = script.Next(llm.Request{Messages: []llm.Message{
		{Role: llm.RoleUser, Content: "make a file"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{Name: "write_file"}}},
		{Role: llm.RoleTool, Content: "ok"},
	}})
	if !ok || r.Message.Content != "done it" {
		t.Fatalf("step 1 = %+v, %v", r, ok)
	}
	// Skill draft prompt returns the skill.
	r, ok = script.Next(llm.Request{Messages: []llm.Message{
		{Role: llm.RoleSystem, Content: SkillDraftMarker},
		{Role: llm.RoleUser, Content: "Original task:\nmake a file with stuff"},
	}})
	if !ok || !strings.HasPrefix(r.Message.Content, "---\nname: make-file") {
		t.Fatalf("skill draft = %q, %v", r.Message.Content, ok)
	}
	// Memory review returns the facts.
	r, ok = script.Next(llm.Request{Messages: []llm.Message{
		{Role: llm.RoleSystem, Content: MemoryReviewMarker},
		{Role: llm.RoleUser, Content: "chat about create file"},
	}})
	if !ok || !strings.Contains(r.Message.Content, `"key":"project"`) {
		t.Fatalf("memory review = %q, %v", r.Message.Content, ok)
	}
	// No match.
	if _, ok := script.Next(llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "unrelated request"}}}); ok {
		t.Fatal("unrelated request should not match")
	}
	// Skill draft without skill and memory without memory return defaults.
	r, ok = script.Next(llm.Request{Messages: []llm.Message{{Role: llm.RoleSystem, Content: SkillDraftMarker}, {Role: llm.RoleUser, Content: "unrelated"}}})
	if !ok || r.Message.Content != "NONE" {
		t.Fatalf("unmatched skill draft = %q, %v", r.Message.Content, ok)
	}
}

func TestScriptValidationAndLoad(t *testing.T) {
	if _, err := ParseScript([]byte(`{"scenarios":[{"name":"empty","match":"x"}]}`)); err == nil {
		t.Error("scenario without steps should fail validation")
	}
	if _, err := ParseScript([]byte(`not json`)); err == nil {
		t.Error("invalid JSON should fail")
	}
	if _, err := LoadScript("does-not-exist.json"); err == nil {
		t.Error("missing file should fail")
	}
	s := &Script{Default: &ScriptScenario{Match: "", Final: "fallback answer"}}
	r, ok := s.Next(llm.Request{})
	if !ok || r.Message.Content != "fallback answer" {
		t.Fatalf("default scenario = %+v, %v", r, ok)
	}
	step := stepToResponse(ScriptStep{Text: "hello", Usage: &llm.Usage{PromptTokens: 3, CompletionTokens: 4, TotalTokens: 7}})
	if step.Message.Content != "hello" || step.Usage.TotalTokens != 7 {
		t.Errorf("stepToResponse = %+v", step)
	}
	memStep := stepToResponse(ScriptStep{Memory: true, Key: "k", Content: "v"})
	if len(memStep.Message.ToolCalls) != 1 || memStep.Message.ToolCalls[0].Name != "memory" {
		t.Errorf("memory step = %+v", memStep.Message.ToolCalls)
	}
}
