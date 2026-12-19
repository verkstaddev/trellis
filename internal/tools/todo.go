package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/auzzybuilds/trellis/internal/llm"
)

// TodoItem is one entry in the agent's plan.
type TodoItem struct {
	Content string `json:"content"`
	Status  string `json:"status"`
}

var todoStatuses = map[string]string{
	"pending": "[ ]", "in_progress": "[~]", "completed": "[x]", "cancelled": "[-]",
}

type todoTool struct{ rt *Runtime }

func (t *todoTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "todo",
		Description: "Replace the task plan with a new list of todos. Use it to track multi-step work. Each item has content and status (pending, in_progress, completed, cancelled). Send an empty list to clear.",
		Parameters: objSchema(map[string]any{
			"todos": map[string]any{
				"type":        "array",
				"description": "The full todo list, in order.",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"content": prop("string", "What needs to be done."),
						"status":  propEnum("string", "Current state.", "pending", "in_progress", "completed", "cancelled"),
					},
					"required":             []string{"content", "status"},
					"additionalProperties": false,
				},
			},
		}, "todos"),
	}
}

func (t *todoTool) Run(ctx context.Context, args json.RawMessage) (Result, error) {
	var a struct {
		Todos *[]TodoItem `json:"todos"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return Result{}, err
	}
	if a.Todos == nil {
		return Result{}, errors.New("todos is required (send [] to clear)")
	}
	items := *a.Todos
	if len(items) > 100 {
		return Result{}, fmt.Errorf("too many todos (%d, max 100)", len(items))
	}
	for i := range items {
		items[i].Content = strings.TrimSpace(items[i].Content)
		if items[i].Content == "" {
			return Result{}, fmt.Errorf("todo %d has empty content", i+1)
		}
		if _, ok := todoStatuses[items[i].Status]; !ok {
			return Result{}, fmt.Errorf("todo %d has invalid status %q", i+1, items[i].Status)
		}
	}
	sid := SessionFrom(ctx)
	t.rt.mu.Lock()
	if t.rt.todos == nil {
		t.rt.todos = map[string][]TodoItem{}
	}
	t.rt.todos[sid] = append([]TodoItem(nil), items...)
	t.rt.mu.Unlock()
	if t.rt.Store != nil && sid != "" {
		if raw, err := json.Marshal(items); err == nil {
			_ = t.rt.Store.SetKV("todos:"+sid, string(raw))
		}
	}
	return Result{Output: FormatTodos(items), Display: fmt.Sprintf("todo (%d items)", len(items))}, nil
}

// FormatTodos renders a todo list with checkboxes and a progress count.
func FormatTodos(items []TodoItem) string {
	if len(items) == 0 {
		return "Todo list cleared."
	}
	var b strings.Builder
	done := 0
	for _, it := range items {
		mark := todoStatuses[it.Status]
		if mark == "" {
			mark = "[ ]"
		}
		if it.Status == "completed" {
			done++
		}
		fmt.Fprintf(&b, "%s %s\n", mark, it.Content)
	}
	fmt.Fprintf(&b, "(%d/%d done)", done, len(items))
	return b.String()
}

// Todos returns a copy of the todo list for a session, loading it from the
// store when it is not cached in memory.
func (rt *Runtime) Todos(ctx context.Context) []TodoItem {
	sid := SessionFrom(ctx)
	rt.mu.Lock()
	items, ok := rt.todos[sid]
	rt.mu.Unlock()
	if ok {
		return append([]TodoItem(nil), items...)
	}
	if rt.Store == nil || sid == "" {
		return nil
	}
	raw, err := rt.Store.GetKV("todos:" + sid)
	if err != nil || raw == "" {
		return nil
	}
	var loaded []TodoItem
	if json.Unmarshal([]byte(raw), &loaded) != nil {
		return nil
	}
	rt.mu.Lock()
	if rt.todos == nil {
		rt.todos = map[string][]TodoItem{}
	}
	rt.todos[sid] = loaded
	rt.mu.Unlock()
	return append([]TodoItem(nil), loaded...)
}
