// Package llm holds the provider-neutral chat types used by every other
// package. Nothing in here knows about HTTP or any specific vendor.
package llm

import (
	"context"
	"encoding/json"
)

// Role is the author of a chat message.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// ToolCall is one function call requested by the model.
type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // raw JSON object as text
}

// Message is one entry in a conversation.
type Message struct {
	Role       Role       `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

// ToolSpec describes a tool to the model using JSON Schema parameters.
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// Request is a single chat completion request.
type Request struct {
	Model       string
	Messages    []Message
	Tools       []ToolSpec
	MaxTokens   int
	Temperature float64
	Stream      bool
}

// Usage reports token counts for one completion.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// Response is a complete model reply for one step.
type Response struct {
	Message      Message
	Usage        Usage
	FinishReason string
	Model        string
}

// Delta is a streamed fragment. Text carries new content; Err marks a stream
// failure; Done marks the end of the stream.
type Delta struct {
	Text string
	Done bool
	Err  error
}

// Provider is the minimal contract for a chat model.
type Provider interface {
	Name() string
	Chat(ctx context.Context, req Request) (Response, error)
}

// StreamingProvider can also return a reply as a stream of text deltas. Tool
// call fragments are assembled by the provider and returned in the final
// Response.
type StreamingProvider interface {
	Stream(ctx context.Context, req Request, onDelta func(Delta)) (Response, error)
}

// Text returns the plain text of a message.
func (m Message) Text() string { return m.Content }

// Clone returns a deep copy of a message slice, safe for concurrent readers.
func CloneMessages(in []Message) []Message {
	out := make([]Message, len(in))
	for i, m := range in {
		out[i] = m
		if m.ToolCalls != nil {
			out[i].ToolCalls = append([]ToolCall(nil), m.ToolCalls...)
		}
	}
	return out
}

// Clone returns a deep copy of a tool spec slice.
func CloneTools(in []ToolSpec) []ToolSpec {
	out := make([]ToolSpec, len(in))
	for i, t := range in {
		out[i] = t
		if t.Parameters != nil {
			out[i].Parameters = append(json.RawMessage(nil), t.Parameters...)
		}
	}
	return out
}
