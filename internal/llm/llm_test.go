package llm

import (
	"encoding/json"
	"testing"
)

func TestCloneMessages(t *testing.T) {
	in := []Message{
		{Role: RoleUser, Content: "hi"},
		{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "1", Name: "read_file", Arguments: `{"path":"a"}`}}},
	}
	out := CloneMessages(in)
	out[0].Content = "changed"
	out[1].ToolCalls[0].Name = "write_file"
	if in[0].Content != "hi" {
		t.Error("content change leaked into the original")
	}
	if in[1].ToolCalls[0].Name != "read_file" {
		t.Error("tool call change leaked into the original")
	}
	if got := CloneMessages(nil); len(got) != 0 {
		t.Errorf("clone nil = %v", got)
	}
}

func TestCloneTools(t *testing.T) {
	params := json.RawMessage(`{"type":"object"}`)
	in := []ToolSpec{{Name: "a", Parameters: params}}
	out := CloneTools(in)
	out[0].Name = "b"
	out[0].Parameters[0] = 'X'
	if in[0].Name != "a" {
		t.Error("name change leaked")
	}
	if string(in[0].Parameters) != `{"type":"object"}` {
		t.Error("parameters change leaked")
	}
}

func TestMessageTextAndRoles(t *testing.T) {
	m := Message{Role: RoleAssistant, Content: "answer"}
	if m.Text() != "answer" {
		t.Errorf("Text() = %q", m.Text())
	}
	if RoleSystem != "system" || RoleUser != "user" || RoleAssistant != "assistant" || RoleTool != "tool" {
		t.Error("role constants changed")
	}
}
