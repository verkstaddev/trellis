// Package tools holds the tools the agent can call: file operations inside a
// sandbox, shell commands through a backend with an approval policy, web
// fetch, a todo list, memory, skills, subagents and MCP bridge tools.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/auzzybuilds/trellis/internal/backend"
	"github.com/auzzybuilds/trellis/internal/llm"
	"github.com/auzzybuilds/trellis/internal/memory"
	"github.com/auzzybuilds/trellis/internal/security"
	"github.com/auzzybuilds/trellis/internal/skills"
	"github.com/auzzybuilds/trellis/internal/store"
)

// Result is what a tool returns to the model. Display is an optional short
// line for the terminal UI.
type Result struct {
	Output  string
	Display string
}

// Tool is one callable tool.
type Tool interface {
	Spec() llm.ToolSpec
	Run(ctx context.Context, args json.RawMessage) (Result, error)
}

// Func adapts a function to Tool.
type Func struct {
	ToolSpec llm.ToolSpec
	Fn       func(ctx context.Context, args json.RawMessage) (Result, error)
}

// Spec returns the tool's spec.
func (f Func) Spec() llm.ToolSpec { return f.ToolSpec }

// Run calls the function.
func (f Func) Run(ctx context.Context, args json.RawMessage) (Result, error) {
	return f.Fn(ctx, args)
}

// Registry is an ordered, concurrency-safe set of tools.
type Registry struct {
	mu    sync.RWMutex
	order []string
	tools map[string]Tool
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{tools: map[string]Tool{}}
}

var toolNameRE = func(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i, r := range name {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-'
		if i == 0 && !(r >= 'a' && r <= 'z') {
			return false
		}
		if !ok {
			return false
		}
	}
	return true
}

// Register adds a tool. Duplicate or invalid names are errors.
func (r *Registry) Register(t Tool) error {
	spec := t.Spec()
	if !toolNameRE(spec.Name) {
		return fmt.Errorf("invalid tool name %q", spec.Name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.tools[spec.Name]; exists {
		return fmt.Errorf("tool %q already registered", spec.Name)
	}
	r.tools[spec.Name] = t
	r.order = append(r.order, spec.Name)
	return nil
}

// RegisterFunc adds a function tool.
func (r *Registry) RegisterFunc(spec llm.ToolSpec, fn func(ctx context.Context, args json.RawMessage) (Result, error)) error {
	return r.Register(Func{ToolSpec: spec, Fn: fn})
}

// Unregister removes a tool.
func (r *Registry) Unregister(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.tools[name]; !ok {
		return
	}
	delete(r.tools, name)
	for i, n := range r.order {
		if n == name {
			r.order = append(r.order[:i], r.order[i+1:]...)
			break
		}
	}
}

// Get looks up a tool.
func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

// Specs returns tool specs in registration order.
func (r *Registry) Specs() []llm.ToolSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]llm.ToolSpec, 0, len(r.order))
	for _, n := range r.order {
		out = append(out, r.tools[n].Spec())
	}
	return out
}

// Names returns registered tool names in order.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string(nil), r.order...)
}

// SubagentSpawner runs an isolated child agent for one task. The agent
// package implements it; the interface lives here to avoid an import cycle.
type SubagentSpawner interface {
	Spawn(ctx context.Context, task string, maxSteps int) (string, error)
}

// Runtime is the shared state tools need. It is safe for concurrent use.
type Runtime struct {
	Sandbox           *security.Sandbox
	Policy            *security.Policy
	Backend           backend.Backend
	Memory            *memory.Manager
	Skills            *skills.Manager
	Store             *store.Store
	Subagents         SubagentSpawner
	HTTP              *http.Client
	AllowPrivateFetch bool
	MaxOutput         int

	mu       sync.RWMutex
	approver security.Approver
	todos    map[string][]TodoItem
}

// SetApprover replaces the approver used for "ask" commands (per turn) and
// returns the previous one so callers can restore it.
func (rt *Runtime) SetApprover(a security.Approver) security.Approver {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	prev := rt.approver
	rt.approver = a
	return prev
}

// Approver returns the current approver.
func (rt *Runtime) Approver() security.Approver {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.approver
}

type sessionKey struct{}

// WithSession attaches a session id to the context for session-scoped tools.
func WithSession(ctx context.Context, sessionID string) context.Context {
	return context.WithValue(ctx, sessionKey{}, sessionID)
}

// SessionFrom returns the session id from the context, or "".
func SessionFrom(ctx context.Context) string {
	v, _ := ctx.Value(sessionKey{}).(string)
	return v
}

// Build registers the built-in tools for a runtime.
func Build(rt *Runtime) *Registry {
	r := NewRegistry()
	must := func(t Tool) {
		if err := r.Register(t); err != nil {
			panic(err)
		}
	}
	must(&readFileTool{rt})
	must(&writeFileTool{rt})
	must(&listDirTool{rt})
	must(&editFileTool{rt})
	must(&shellTool{rt})
	must(&webFetchTool{rt})
	must(&todoTool{rt})
	if rt.Memory != nil {
		must(&memoryTool{rt})
	}
	if rt.Skills != nil {
		must(&skillTool{rt})
	}
	if rt.Subagents != nil {
		must(&subagentTool{rt})
	}
	return r
}

// objSchema builds a JSON Schema object from properties and required names.
func objSchema(props map[string]any, required ...string) json.RawMessage {
	// Sort keys so generated schemas are deterministic.
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(`{"type":"object","properties":{`)
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		vb, _ := json.Marshal(props[k])
		b.Write(kb)
		b.WriteByte(':')
		b.Write(vb)
	}
	b.WriteString(`}`)
	if len(required) > 0 {
		rb, _ := json.Marshal(required)
		b.WriteString(`,"required":`)
		b.Write(rb)
	}
	b.WriteString(`,"additionalProperties":false}`)
	return json.RawMessage(b.String())
}

func prop(typ, desc string) map[string]any {
	return map[string]any{"type": typ, "description": desc}
}

func propEnum(typ, desc string, values ...string) map[string]any {
	return map[string]any{"type": typ, "description": desc, "enum": values}
}

func decodeArgs(args json.RawMessage, v any) error {
	trimmed := strings.TrimSpace(string(args))
	if trimmed == "" || trimmed == "null" {
		trimmed = "{}"
	}
	if err := json.Unmarshal([]byte(trimmed), v); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

// truncate cuts s to at most max bytes (on a rune boundary) and notes it.
func truncate(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8Start(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n...(truncated, %d bytes total)", len(s))
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// ErrNotAvailable is returned by optional tools with no backing service.
var ErrNotAvailable = errors.New("tool is not available in this session")

// DefaultHTTPClient is used for web fetch when the runtime has no client.
func DefaultHTTPClient() *http.Client { return &http.Client{Timeout: 20 * time.Second} }
