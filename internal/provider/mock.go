package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/verkstaddev/trellis/internal/llm"
)

// Prompt markers used by agent prompts so a mock provider can tell skill
// drafting and memory review apart from normal turns.
const (
	SkillDraftMarker   = "TRELLIS_SKILL_DRAFT"
	MemoryReviewMarker = "TRELLIS_MEMORY_REVIEW"
)

// Mock is a deterministic provider for tests, evals and offline demos. It can
// answer from a queue, from a recorded script file, or from an OnChat hook.
type Mock struct {
	mu         sync.Mutex
	name       string
	queue      []llm.Response
	requests   []llm.Request
	onChat     func(req llm.Request, call int) (llm.Response, error)
	script     *Script
	calls      int
	streaming  bool
	chunkSize  int
	hangOnCall int
}

// NewMock returns an empty mock provider that answers with a simple echo.
func NewMock() *Mock { return &Mock{name: "mock", chunkSize: 6} }

// NewQueued returns a mock that serves the given responses in order.
func NewQueued(responses ...llm.Response) *Mock {
	m := NewMock()
	m.queue = append(m.queue, responses...)
	return m
}

// Text builds a plain assistant response.
func Text(s string) llm.Response {
	return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: s}, FinishReason: "stop"}
}

// ToolCall builds a response with one tool call. Empty IDs are filled by the
// mock at serve time so repeated calls stay unique.
func ToolCall(name, argsJSON string) llm.Response {
	return ToolCalls(llm.ToolCall{Name: name, Arguments: argsJSON})
}

// ToolCalls builds a response with several tool calls.
func ToolCalls(calls ...llm.ToolCall) llm.Response {
	return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: calls}, FinishReason: "tool_calls"}
}

// ToolJSON marshals args to JSON and builds a single tool call response.
func ToolJSON(name string, args any) llm.Response {
	raw, err := json.Marshal(args)
	if err != nil {
		raw = []byte("{}")
	}
	return ToolCall(name, string(raw))
}

// Name returns the provider name.
func (m *Mock) Name() string {
	if m.name == "" {
		return "mock"
	}
	return m.name
}

// Enqueue appends scripted responses to the queue.
func (m *Mock) Enqueue(responses ...llm.Response) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queue = append(m.queue, responses...)
}

// SetOnChat installs a fallback hook used when the queue and script have no
// answer. call is the 1-based call number.
func (m *Mock) SetOnChat(fn func(req llm.Request, call int) (llm.Response, error)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onChat = fn
}

// SetScript installs a recorded scenario script.
func (m *Mock) SetScript(s *Script) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.script = s
}

// SetChunkSize controls how many runes each streamed delta carries.
func (m *Mock) SetChunkSize(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n < 1 {
		n = 1
	}
	m.chunkSize = n
}

// SetStreaming forces Stream to emit deltas even when no chunk size was set.
func (m *Mock) SetStreaming(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.streaming = on
}

// HangOnCall makes the given 1-based call block until its context is
// cancelled. It is used by cancellation and interrupt tests.
func (m *Mock) HangOnCall(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hangOnCall = n
}

// Requests returns a copy of every request the mock received.
func (m *Mock) Requests() []llm.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]llm.Request, len(m.requests))
	for i, req := range m.requests {
		out[i] = cloneRequest(req)
	}
	return out
}

// CallCount returns how many times the mock was called.
func (m *Mock) CallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

// Chat returns the next response.
func (m *Mock) Chat(ctx context.Context, req llm.Request) (llm.Response, error) {
	return m.serve(ctx, req, nil)
}

// Stream returns the next response and streams its text in chunks.
func (m *Mock) Stream(ctx context.Context, req llm.Request, onDelta func(llm.Delta)) (llm.Response, error) {
	if onDelta == nil {
		return m.Chat(ctx, req)
	}
	return m.serve(ctx, req, onDelta)
}

func (m *Mock) serve(ctx context.Context, req llm.Request, onDelta func(llm.Delta)) (llm.Response, error) {
	m.mu.Lock()
	m.calls++
	call := m.calls
	hang := m.hangOnCall == call
	m.requests = append(m.requests, cloneRequest(req))
	m.mu.Unlock()

	if hang {
		<-ctx.Done()
		return llm.Response{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return llm.Response{}, err
	}

	resp, err := m.pick(req, call)
	if err != nil {
		return llm.Response{}, err
	}
	resp = m.normalize(resp, call)
	if onDelta != nil && resp.Message.Content != "" {
		chunk := m.chunkSize
		if chunk < 1 {
			chunk = 6
		}
		runes := []rune(resp.Message.Content)
		for i := 0; i < len(runes); i += chunk {
			if err := ctx.Err(); err != nil {
				return llm.Response{}, err
			}
			end := i + chunk
			if end > len(runes) {
				end = len(runes)
			}
			onDelta(llm.Delta{Text: string(runes[i:end])})
		}
		if err := ctx.Err(); err != nil {
			return llm.Response{}, err
		}
		onDelta(llm.Delta{Done: true})
	}
	return resp, nil
}

func cloneRequest(req llm.Request) llm.Request {
	cp := req
	cp.Messages = llm.CloneMessages(req.Messages)
	cp.Tools = llm.CloneTools(req.Tools)
	return cp
}

func (m *Mock) pick(req llm.Request, call int) (llm.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.queue) > 0 {
		resp := m.queue[0]
		m.queue = m.queue[1:]
		return resp, nil
	}
	if m.script != nil {
		if resp, ok := m.script.Next(req); ok {
			return resp, nil
		}
	}
	if m.onChat != nil {
		fn := m.onChat
		m.mu.Unlock()
		resp, err := fn(req, call)
		m.mu.Lock()
		return resp, err
	}
	return defaultMockResponse(req), nil
}

func (m *Mock) normalize(resp llm.Response, call int) llm.Response {
	if resp.Message.Role == "" {
		resp.Message.Role = llm.RoleAssistant
	}
	for i := range resp.Message.ToolCalls {
		if resp.Message.ToolCalls[i].ID == "" {
			resp.Message.ToolCalls[i].ID = fmt.Sprintf("call_%d_%d", call, i+1)
		}
		if resp.Message.ToolCalls[i].Arguments == "" {
			resp.Message.ToolCalls[i].Arguments = "{}"
		}
	}
	if resp.FinishReason == "" {
		if len(resp.Message.ToolCalls) > 0 {
			resp.FinishReason = "tool_calls"
		} else {
			resp.FinishReason = "stop"
		}
	}
	if resp.Model == "" {
		resp.Model = "mock-model"
	}
	if resp.Usage.TotalTokens == 0 && resp.Usage.PromptTokens == 0 && resp.Usage.CompletionTokens == 0 {
		resp.Usage = estimateUsage(resp)
	}
	return resp
}

func estimateUsage(resp llm.Response) (u llm.Usage) {
	u.CompletionTokens = (len(resp.Message.Content) + 3) / 4
	u.TotalTokens = u.CompletionTokens
	return u
}

func lastUser(messages []llm.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == llm.RoleUser {
			return messages[i].Content
		}
	}
	return ""
}

func defaultMockResponse(req llm.Request) llm.Response {
	all := ""
	for _, msg := range req.Messages {
		if msg.Role == llm.RoleSystem {
			all += msg.Content + "\n"
		}
	}
	last := lastUser(req.Messages)
	full := all + last
	switch {
	case strings.Contains(full, SkillDraftMarker):
		return Text("NONE")
	case strings.Contains(full, MemoryReviewMarker):
		return Text("[]")
	}
	if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == llm.RoleTool {
		return Text("Done.")
	}
	if last == "" {
		return Text("Hello from the mock provider.")
	}
	return Text("Mock reply: " + last)
}

var (
	_ llm.Provider          = (*Mock)(nil)
	_ llm.StreamingProvider = (*Mock)(nil)
)

// ---------------------------------------------------------------------------
// Recorded scripts
// ---------------------------------------------------------------------------

// Script is a set of recorded fake-provider scenarios. It lets the mock act
// like a multi-step agent without a live model: the next step is chosen from
// how many assistant messages follow the last user message.
type Script struct {
	Scenarios []ScriptScenario `json:"scenarios"`
	Default   *ScriptScenario  `json:"default,omitempty"`
}

// ScriptScenario is one recorded task.
type ScriptScenario struct {
	Name    string       `json:"name,omitempty"`
	Match   string       `json:"match"` // comma-separated substrings, any match selects it
	Steps   []ScriptStep `json:"steps"`
	Skill   string       `json:"skill,omitempty"`  // reply to a skill-draft prompt
	Memory  string       `json:"memory,omitempty"` // reply to a memory-review prompt (JSON facts)
	Final   string       `json:"final,omitempty"`  // used when steps run out
	Summary string       `json:"summary,omitempty"`
}

// ScriptStep is one recorded assistant step.
type ScriptStep struct {
	Text      string       `json:"text,omitempty"`
	ToolCalls []ScriptCall `json:"tool_calls,omitempty"`
	Memory    bool         `json:"memory,omitempty"` // run the memory tool first
	Key       string       `json:"key,omitempty"`
	Content   string       `json:"content,omitempty"`
	Kind      string       `json:"kind,omitempty"`
	Usage     *llm.Usage   `json:"usage,omitempty"`
}

// ScriptCall is one recorded tool call with JSON arguments.
type ScriptCall struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// LoadScript reads a script JSON file.
func LoadScript(path string) (*Script, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read mock script: %w", err)
	}
	return ParseScript(raw)
}

// ParseScript parses script JSON.
func ParseScript(raw []byte) (*Script, error) {
	var s Script
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("parse mock script: %w", err)
	}
	for i, sc := range s.Scenarios {
		if len(sc.Steps) == 0 && sc.Final == "" {
			return nil, fmt.Errorf("scenario %d (%s) has no steps and no final text", i, sc.Name)
		}
	}
	return &s, nil
}

func (s *Script) match(text string) *ScriptScenario {
	lower := strings.ToLower(text)
	for i := range s.Scenarios {
		sc := &s.Scenarios[i]
		for _, part := range strings.Split(sc.Match, ",") {
			part = strings.ToLower(strings.TrimSpace(part))
			if part != "" && strings.Contains(lower, part) {
				return sc
			}
		}
	}
	return s.Default
}

// Next picks the response for a request, or reports false when no scenario
// applies.
func (s *Script) Next(req llm.Request) (llm.Response, bool) {
	if s == nil {
		return llm.Response{}, false
	}
	var sys strings.Builder
	for _, m := range req.Messages {
		if m.Role == llm.RoleSystem {
			sys.WriteString(m.Content)
			sys.WriteString("\n")
		}
	}
	allUser := ""
	for _, m := range req.Messages {
		if m.Role == llm.RoleUser {
			allUser += m.Content + "\n"
		}
	}
	last := lastUser(req.Messages)

	if strings.Contains(sys.String(), SkillDraftMarker) {
		sc := s.match(last + "\n" + allUser)
		if sc != nil && strings.TrimSpace(sc.Skill) != "" {
			return Text(sc.Skill), true
		}
		return Text("NONE"), true
	}
	if strings.Contains(sys.String(), MemoryReviewMarker) {
		sc := s.match(allUser + "\n" + last)
		if sc != nil && strings.TrimSpace(sc.Memory) != "" {
			return Text(sc.Memory), true
		}
		return Text("[]"), true
	}
	sc := s.match(last)
	if sc == nil {
		return llm.Response{}, false
	}
	// Count assistant messages after the last user message.
	idx := 0
	for i := len(req.Messages) - 1; i >= 0; i-- {
		m := req.Messages[i]
		if m.Role == llm.RoleUser {
			break
		}
		if m.Role == llm.RoleAssistant {
			idx++
		}
	}
	if idx < len(sc.Steps) {
		return stepToResponse(sc.Steps[idx]), true
	}
	if sc.Final != "" {
		return Text(sc.Final), true
	}
	return llm.Response{}, false
}

func stepToResponse(st ScriptStep) llm.Response {
	var resp llm.Response
	if st.Text != "" {
		resp.Message.Content = st.Text
	}
	for _, c := range st.ToolCalls {
		args := strings.TrimSpace(string(c.Arguments))
		if args == "" {
			args = "{}"
		}
		resp.Message.ToolCalls = append(resp.Message.ToolCalls, llm.ToolCall{Name: c.Name, Arguments: args})
	}
	if st.Memory {
		kind := st.Kind
		if kind == "" {
			kind = "work"
		}
		content := st.Content
		if content == "" {
			content = st.Text
		}
		args, _ := json.Marshal(map[string]string{"action": "add", "kind": kind, "key": st.Key, "content": content})
		resp.Message.ToolCalls = append(resp.Message.ToolCalls, llm.ToolCall{Name: "memory", Arguments: string(args)})
		resp.Message.Content = ""
	}
	if st.Usage != nil {
		resp.Usage = *st.Usage
	}
	return resp
}

// ErrScriptNotFound is returned by helper code when a script has no scenario.
var ErrScriptNotFound = errors.New("mock script has no matching scenario")
