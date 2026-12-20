package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/verkstaddev/trellis/internal/agent"
	"github.com/verkstaddev/trellis/internal/store"
)

// CronExecutor runs a cron job's prompt or skill through the agent in a
// dedicated session and returns the final answer. Delivery is handled by the
// scheduler's deliverer.
func (a *App) CronExecutor() func(ctx context.Context, job store.CronJob) (string, error) {
	return func(ctx context.Context, job store.CronJob) (string, error) {
		prompt := strings.TrimSpace(job.Prompt)
		if strings.TrimSpace(job.Skill) != "" {
			sk, err := a.Skills.Get(strings.TrimSpace(job.Skill))
			if err != nil {
				return "", fmt.Errorf("cron job %s: skill %q: %w", job.ID, job.Skill, err)
			}
			var b strings.Builder
			fmt.Fprintf(&b, "Run the saved skill %q for this job.\n\n%s\n", sk.Name, sk.Markdown())
			if prompt != "" {
				b.WriteString("\nTask: " + prompt)
			} else {
				b.WriteString("\nTask: carry out the skill.")
			}
			prompt = b.String()
		}
		if prompt == "" {
			return "", errors.New("cron job has neither a prompt nor a skill")
		}
		sid := "cron-" + job.ID
		if _, err := a.Store.EnsureSession(sid, "Cron: "+oneLine(prompt, 50), "cron"); err != nil {
			return "", err
		}
		res, err := a.Runner.RunTurn(ctx, sid, prompt, agent.TurnOptions{
			Platform:     "cron",
			DisableLearn: true,
		})
		if err != nil {
			if res != nil && strings.TrimSpace(res.FinalText) != "" {
				return res.FinalText, err
			}
			return "", err
		}
		out := strings.TrimSpace(res.FinalText)
		if out == "" {
			out = "(no output)"
		}
		return out, nil
	}
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return strings.TrimRight(string(r[:max]), " ") + "..."
	}
	return s
}

// MCPServers returns the connected MCP servers and their tools.
func (a *App) MCPServers() []MCPStatus {
	return append([]MCPStatus(nil), a.mcpServers...)
}

// FormatDuration renders a short duration for logs.
func FormatDuration(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}
