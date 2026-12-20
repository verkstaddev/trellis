package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/verkstaddev/trellis/internal/config"
	"github.com/verkstaddev/trellis/internal/tools"
)

// depthKey carries the current agent depth in a tool context.
type depthKey struct{}

// subagentState is shared by a root runner and all of its children so the
// concurrency and count limits apply to the whole tree.
type subagentState struct {
	mu     sync.Mutex
	active int
	total  int
}

const defaultChildSteps = 8

// Spawn runs an isolated child agent for one task. The child has its own
// session, history, system prompt and step budget; only the final answer is
// returned to the parent. Limits:
//
//   - depth: a child at depth > MaxDepth is refused
//   - count: at most MaxChildren children may run at the same time
//   - steps: the child's budget is clamped to [1, parent MaxSteps]
//   - cancellation: the child's context derives from the caller's context, so
//     cancelling the parent turn cancels the child
func (r *Runner) Spawn(ctx context.Context, task string, maxSteps int) (string, error) {
	task = strings.TrimSpace(task)
	if task == "" {
		return "", fmt.Errorf("subagent: task is empty")
	}
	parentDepth, _ := ctx.Value(depthKey{}).(int)
	childDepth := parentDepth + 1
	if childDepth > r.maxDepth {
		return "", fmt.Errorf("%w: depth %d exceeds max depth %d", ErrSubagentLimit, childDepth, r.maxDepth)
	}
	state := r.state
	state.mu.Lock()
	if state.active >= r.maxChildren {
		active := state.active
		state.mu.Unlock()
		return "", fmt.Errorf("%w: %d subagents already running (max %d)", ErrSubagentLimit, active, r.maxChildren)
	}
	state.active++
	state.total++
	n := state.total
	state.mu.Unlock()
	defer func() {
		state.mu.Lock()
		state.active--
		state.mu.Unlock()
	}()

	budget := maxSteps
	if budget <= 0 {
		budget = defaultChildSteps
	}
	if budget > r.maxSteps {
		budget = r.maxSteps
	}
	if budget < 1 {
		budget = 1
	}

	parentSession := tools.SessionFrom(ctx)
	if parentSession == "" {
		parentSession = "root"
	}
	childSession := fmt.Sprintf("sub-%s-%d", parentSession, n)

	prompt := r.systemPrompt + fmt.Sprintf("\n\n# Subagent\nYou are a subagent at depth %d (max %d). You get one task from a parent agent and your final message is the only thing it sees. Work independently, do not ask the user questions, verify your work when you can, and end with a short result.", childDepth, r.maxDepth)

	child, err := New(Options{
		Provider:     r.provider,
		Model:        r.Model(),
		MaxTokens:    r.maxTokens,
		Temperature:  r.temperature,
		MaxSteps:     budget,
		SystemPrompt: prompt,
		Registry:     r.registry,
		Runtime:      r.runtime,
		Store:        r.store,
		Skills:       r.skills,
		Memory:       r.memory,
		Learning:     config.LearningConfig{Enabled: false, MinSteps: 1},
		MemoryCfg:    config.MemoryConfig{Enabled: false, NudgeEvery: 1},
		MaxDepth:     r.maxDepth,
		MaxChildren:  r.maxChildren,
	})
	if err != nil {
		return "", err
	}
	child.depth = childDepth
	child.state = state
	child.now = r.now
	child.summarizer = r.summarizer

	_, _ = r.store.EnsureSession(childSession, "subagent: "+oneLine(task, 50), "subagent")

	opts := TurnOptions{Platform: "subagent", DisableLearn: true, NoMemoryNudge: true}
	res, runErr := child.RunTurn(ctx, childSession, task, opts)
	if runErr != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("subagent cancelled: %w", ctx.Err())
		}
		switch {
		case isStepLimit(runErr):
			return "", fmt.Errorf("subagent %s: %w after %d steps", childSession, runErr, res.Steps)
		default:
			return "", fmt.Errorf("subagent %s: %w", childSession, runErr)
		}
	}
	text := strings.TrimSpace(res.FinalText)
	if text == "" {
		text = "(subagent returned no answer)"
	}
	return text, nil
}

func isStepLimit(err error) bool { return errors.Is(err, ErrStepLimit) }
