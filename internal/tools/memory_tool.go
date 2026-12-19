package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/auzzybuilds/trellis/internal/llm"
)

type memoryTool struct{ rt *Runtime }

func (t *memoryTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "memory",
		Description: "Save, change, forget, list or search durable facts about the user (kind=user) or the work (kind=work). Use add for new facts, update for existing keys, forget to delete, search to look up facts and past sessions.",
		Parameters: objSchema(map[string]any{
			"action":  propEnum("string", "Operation to perform.", "add", "update", "forget", "list", "search"),
			"kind":    propEnum("string", "Fact namespace: user or work.", "user", "work"),
			"key":     prop("string", "Short fact key, for example 'name' or 'editor'."),
			"content": prop("string", "Fact text. Keep it short and durable."),
			"query":   prop("string", "Search text (for action=search)."),
			"limit":   prop("integer", "Maximum results for list or search. Default 10."),
		}, "action"),
	}
}

func (t *memoryTool) Run(ctx context.Context, args json.RawMessage) (Result, error) {
	var a struct {
		Action  string `json:"action"`
		Kind    string `json:"kind"`
		Key     string `json:"key"`
		Content string `json:"content"`
		Query   string `json:"query"`
		Limit   int    `json:"limit"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return Result{}, err
	}
	if a.Limit <= 0 || a.Limit > 50 {
		a.Limit = 10
	}
	switch strings.ToLower(strings.TrimSpace(a.Action)) {
	case "add":
		mem, err := t.rt.Memory.Add(a.Kind, a.Key, a.Content)
		if err != nil {
			return Result{}, err
		}
		return Result{Output: fmt.Sprintf("Saved %s/%s: %s", mem.Kind, mem.Key, mem.Content), Display: fmt.Sprintf("memory add %s/%s", mem.Kind, mem.Key)}, nil
	case "update":
		if strings.TrimSpace(a.Kind) == "" {
			return Result{}, errors.New("kind is required for update (user or work)")
		}
		mem, err := t.rt.Memory.Update(a.Kind, a.Key, a.Content)
		if err != nil {
			return Result{}, err
		}
		return Result{Output: fmt.Sprintf("Updated %s/%s: %s", mem.Kind, mem.Key, mem.Content), Display: fmt.Sprintf("memory update %s/%s", mem.Kind, mem.Key)}, nil
	case "forget":
		if strings.TrimSpace(a.Kind) == "" {
			return Result{}, errors.New("kind is required for forget (user or work)")
		}
		ok, err := t.rt.Memory.Forget(a.Kind, a.Key)
		if err != nil {
			return Result{}, err
		}
		if !ok {
			return Result{Output: fmt.Sprintf("No fact found for %s/%s", a.Kind, a.Key)}, nil
		}
		return Result{Output: fmt.Sprintf("Forgot %s/%s", a.Kind, a.Key), Display: fmt.Sprintf("memory forget %s/%s", a.Kind, a.Key)}, nil
	case "list":
		facts, err := t.rt.Memory.List(strings.ToLower(strings.TrimSpace(a.Kind)))
		if err != nil {
			return Result{}, err
		}
		if len(facts) == 0 {
			return Result{Output: "No facts saved."}, nil
		}
		var b strings.Builder
		for i, f := range facts {
			if i >= a.Limit {
				fmt.Fprintf(&b, "... (%d more)\n", len(facts)-i)
				break
			}
			fmt.Fprintf(&b, "%s/%s: %s\n", f.Kind, f.Key, f.Content)
		}
		return Result{Output: strings.TrimRight(b.String(), "\n"), Display: fmt.Sprintf("memory list (%d facts)", len(facts))}, nil
	case "search":
		q := strings.TrimSpace(a.Query)
		if q == "" {
			return Result{}, errors.New("query is required for search")
		}
		var b strings.Builder
		hits, err := t.rt.Memory.Search(q, a.Limit)
		if err != nil {
			return Result{}, err
		}
		if len(hits) > 0 {
			b.WriteString("Facts:\n")
			for _, h := range hits {
				fmt.Fprintf(&b, "- [%s] %s/%s: %s\n", h.Snippet, h.Kind, h.Key, h.Content)
			}
		}
		if t.rt.Store != nil {
			shits, err := t.rt.Store.SearchMessages(q, a.Limit)
			if err == nil && len(shits) > 0 {
				b.WriteString("\nPast sessions:\n")
				for _, h := range shits {
					title := h.SessionTitle
					if title == "" {
						title = h.SessionID
					}
					fmt.Fprintf(&b, "- [%s] %s (%s): %s\n", h.Role, title, h.SessionID, h.Snippet)
				}
			}
		}
		if b.Len() == 0 {
			return Result{Output: "No matching facts or sessions."}, nil
		}
		return Result{Output: strings.TrimRight(b.String(), "\n"), Display: fmt.Sprintf("memory search %q", q)}, nil
	default:
		return Result{}, fmt.Errorf("unknown memory action %q (use add, update, forget, list or search)", a.Action)
	}
}
