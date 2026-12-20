package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/verkstaddev/trellis/internal/llm"
)

type skillTool struct{ rt *Runtime }

func (t *skillTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "skill",
		Description: "List saved skills or show one skill's full procedure by name. Matching skills are already included in your system prompt; use this to read another skill in full.",
		Parameters: objSchema(map[string]any{
			"action": propEnum("string", "list or show.", "list", "show"),
			"name":   prop("string", "Skill name (for action=show)."),
		}, "action"),
	}
}

func (t *skillTool) Run(ctx context.Context, args json.RawMessage) (Result, error) {
	var a struct {
		Action string `json:"action"`
		Name   string `json:"name"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return Result{}, err
	}
	switch strings.ToLower(strings.TrimSpace(a.Action)) {
	case "list":
		list, err := t.rt.Skills.List()
		if err != nil {
			return Result{}, err
		}
		if len(list) == 0 {
			return Result{Output: "No skills saved yet."}, nil
		}
		var b strings.Builder
		for _, sk := range list {
			fmt.Fprintf(&b, "- %s (v%d): %s\n", sk.Name, sk.Version, sk.Description)
		}
		return Result{Output: strings.TrimRight(b.String(), "\n"), Display: fmt.Sprintf("skill list (%d)", len(list))}, nil
	case "show":
		name := strings.TrimSpace(a.Name)
		if name == "" {
			return Result{}, errors.New("name is required for show")
		}
		sk, err := t.rt.Skills.Get(name)
		if err != nil {
			return Result{}, err
		}
		return Result{Output: sk.Markdown(), Display: fmt.Sprintf("skill show %s (v%d)", sk.Name, sk.Version)}, nil
	default:
		return Result{}, fmt.Errorf("unknown skill action %q (use list or show)", a.Action)
	}
}

type subagentTool struct{ rt *Runtime }

func (t *subagentTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "subagent",
		Description: "Start an isolated child agent for one self-contained task. The child has its own context and step budget and returns its final answer. Use it for independent work that can run in parallel or would clutter this conversation.",
		Parameters: objSchema(map[string]any{
			"task":      prop("string", "Complete, self-contained instructions for the child agent."),
			"max_steps": prop("integer", "Step budget for the child. Defaults to the configured limit."),
		}, "task"),
	}
}

func (t *subagentTool) Run(ctx context.Context, args json.RawMessage) (Result, error) {
	var a struct {
		Task     string `json:"task"`
		MaxSteps int    `json:"max_steps"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return Result{}, err
	}
	if strings.TrimSpace(a.Task) == "" {
		return Result{}, errors.New("task is required")
	}
	if t.rt.Subagents == nil {
		return Result{}, ErrNotAvailable
	}
	out, err := t.rt.Subagents.Spawn(ctx, a.Task, a.MaxSteps)
	if err != nil {
		return Result{}, err
	}
	return Result{Output: out, Display: "subagent: " + firstLineOf(a.Task)}, nil
}
