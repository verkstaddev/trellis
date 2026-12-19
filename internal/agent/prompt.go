package agent

import (
	"fmt"
	"strings"

	"github.com/auzzybuilds/trellis/internal/llm"
	"github.com/auzzybuilds/trellis/internal/provider"
)

// DefaultSystemPrompt is the base instruction for the agent.
const DefaultSystemPrompt = `You are Trellis, a personal coding and assistant agent. You work inside the user's workspace with tools and keep answers short and concrete.

Rules:
- Use the tools to inspect and change files. Never claim a tool ran or invent its output.
- File tools stay inside the workspace sandbox. The shell tool uses an approval policy; a denied or rejected command is final, so ask the user instead of trying a workaround.
- Prefer small, verifiable steps. After changing code, run the relevant check when it is available.
- When a saved skill applies to the request, follow its steps. Adapt the steps when the situation differs and say what you changed.
- When the user shares a durable fact about themselves or their work, save it with the memory tool.
- For multi-step work, keep a short todo list with the todo tool.
- Use the subagent tool only for independent, self-contained tasks that benefit from parallel work.
- Answer in the language of the user. Keep the final answer focused on what was done and what is still open.`

// SkillDraftPrompt asks the model for a reusable skill after a complex task.
const SkillDraftPrompt = provider.SkillDraftMarker + `
You turn a completed task into a reusable skill for Trellis. Return ONLY a SKILL.md document and nothing else, or the single word NONE when the task was too specific or too routine to reuse.

The document must use this exact shape:
---
name: short-lowercase-hyphen-name
description: one line about when to use the skill
keywords: comma, separated, trigger, words
version: 1
---

# Title

## When to use
...

## Steps
1. ...

## Checks
- ...

Rules: general steps, no secrets, no user-specific paths or names, keep it under 40 lines, keywords should be words a user would naturally write when asking for this kind of task.`

// BuildSkillDraftInput formats a run transcript for the drafting call.
func BuildSkillDraftInput(task, transcript string) string {
	var b strings.Builder
	b.WriteString("Original task:\n" + strings.TrimSpace(task) + "\n\nRun transcript:\n")
	if r := []rune(strings.TrimSpace(transcript)); len(r) > 7000 {
		transcript = string(r[:7000]) + "\n...(truncated)"
	}
	b.WriteString(strings.TrimSpace(transcript))
	return b.String()
}

// Transcript renders messages into a compact text log for learning and memory
// review. Tool calls show their names and arguments; tool results are cut
// short.
func Transcript(msgs []llm.Message, maxBytes int) string {
	var b strings.Builder
	for _, m := range msgs {
		switch m.Role {
		case llm.RoleUser:
			b.WriteString("USER: " + clip(strings.TrimSpace(m.Content), 1200) + "\n")
		case llm.RoleAssistant:
			if strings.TrimSpace(m.Content) != "" {
				b.WriteString("ASSISTANT: " + clip(strings.TrimSpace(m.Content), 1200) + "\n")
			}
			for _, tc := range m.ToolCalls {
				b.WriteString(fmt.Sprintf("TOOL CALL: %s %s\n", tc.Name, clip(tc.Arguments, 400)))
			}
		case llm.RoleTool:
			b.WriteString(fmt.Sprintf("TOOL RESULT (%s): %s\n", m.Name, clip(strings.TrimSpace(m.Content), 500)))
		}
	}
	out := b.String()
	if maxBytes > 0 && len(out) > maxBytes {
		out = out[len(out)-maxBytes:]
		if i := strings.IndexByte(out, '\n'); i >= 0 {
			out = out[i+1:]
		}
		out = "...(earlier lines omitted)\n" + out
	}
	return out
}

func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + "..."
}
