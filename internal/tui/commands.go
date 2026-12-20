package tui

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/verkstaddev/trellis/internal/agent"
	"github.com/verkstaddev/trellis/internal/app"
	"github.com/verkstaddev/trellis/internal/llm"
	"github.com/verkstaddev/trellis/internal/security"
	"github.com/verkstaddev/trellis/internal/store"
	"github.com/verkstaddev/trellis/internal/tools"
)

// Chat holds the terminal chat state shared by the raw TUI and line mode:
// the current session and the slash command handlers.
type Chat struct {
	App       *app.App
	SessionID string

	mu  sync.Mutex
	seq int
	now func() time.Time
}

// NewChat starts a chat with a fresh session.
func NewChat(a *app.App) *Chat {
	c := &Chat{App: a, now: time.Now}
	c.mu.Lock()
	c.SessionID = c.nextSessionIDLocked()
	sid := c.SessionID
	c.mu.Unlock()
	_, _ = a.Store.EnsureSession(sid, "New chat", "cli")
	return c
}

func (c *Chat) nextSessionIDLocked() string {
	c.seq++
	return fmt.Sprintf("cli-%s-%d", c.now().UTC().Format("20060102-150405"), c.seq)
}

// CurrentSession returns the active session id.
func (c *Chat) CurrentSession() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.SessionID
}

// NewSession switches to a fresh session and returns its id.
func (c *Chat) NewSession() string {
	c.mu.Lock()
	c.SessionID = c.nextSessionIDLocked()
	sid := c.SessionID
	c.mu.Unlock()
	_, _ = c.App.Store.EnsureSession(sid, "New chat", "cli")
	return sid
}

// SlashResult is the outcome of a slash command.
type SlashResult struct {
	Output string
	Quit   bool
	Rerun  string // text to run as a new turn (used by /retry)
}

// IsSlash reports whether a line is a slash command.
func IsSlash(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, "/")
}

// ExecSlash runs one slash command and returns what to print. It does not run
// agent turns itself; /retry returns Rerun for the caller to run.
func (c *Chat) ExecSlash(ctx context.Context, line string) SlashResult {
	line = strings.TrimSpace(line)
	fields := strings.Fields(line)
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/") {
		return SlashResult{Output: "Not a command."}
	}
	name := strings.ToLower(fields[0])
	args := strings.TrimSpace(strings.TrimPrefix(line, fields[0]))
	switch name {
	case "/exit", "/quit":
		return SlashResult{Quit: true}
	case "/help":
		return SlashResult{Output: c.helpText()}
	case "/new":
		sid := c.NewSession()
		return SlashResult{Output: "Started a new session: " + sid}
	case "/model":
		if args == "" {
			return SlashResult{Output: fmt.Sprintf("Model: %s (provider %s)", c.App.Runner.Model(), c.App.Runner.ProviderName())}
		}
		c.App.Runner.SetModel(args)
		c.App.Cfg.Model = args
		if err := c.App.Cfg.Save(); err != nil {
			return SlashResult{Output: "Model set to " + args + " for this session, but saving the config failed: " + err.Error()}
		}
		return SlashResult{Output: "Model set to " + args + " and saved to config."}
	case "/skills":
		return SlashResult{Output: c.skillsText(args)}
	case "/usage":
		return SlashResult{Output: c.usageText()}
	case "/compress":
		sid := c.CurrentSession()
		summary, err := c.App.Runner.Compress(ctx, sid, 2)
		if err != nil {
			return SlashResult{Output: "Could not compress: " + err.Error()}
		}
		if strings.TrimSpace(summary) == "" {
			return SlashResult{Output: "Nothing to compress yet."}
		}
		return SlashResult{Output: "Session compressed. Summary is now included in the system prompt for this session:\n" + summary}
	case "/retry":
		sid := c.CurrentSession()
		recs, err := c.App.Store.ListMessages(sid)
		if err != nil {
			return SlashResult{Output: "Could not read the session: " + err.Error()}
		}
		var lastUser *store.MessageRecord
		for i := len(recs) - 1; i >= 0; i-- {
			if recs[i].Message.Role == llm.RoleUser {
				lastUser = &recs[i]
				break
			}
		}
		if lastUser == nil {
			return SlashResult{Output: "Nothing to retry: no user message in this session."}
		}
		text := lastUser.Message.Content
		if _, err := c.App.Store.DeleteMessagesFrom(sid, lastUser.ID); err != nil {
			return SlashResult{Output: "Could not prepare the retry: " + err.Error()}
		}
		return SlashResult{Output: "Retrying: " + firstLine(text, 80), Rerun: text}
	case "/undo":
		sid := c.CurrentSession()
		recs, err := c.App.Store.ListMessages(sid)
		if err != nil {
			return SlashResult{Output: "Could not read the session: " + err.Error()}
		}
		var lastUser *store.MessageRecord
		for i := len(recs) - 1; i >= 0; i-- {
			if recs[i].Message.Role == llm.RoleUser {
				lastUser = &recs[i]
				break
			}
		}
		if lastUser == nil {
			return SlashResult{Output: "Nothing to undo."}
		}
		if _, err := c.App.Store.DeleteMessagesFrom(sid, lastUser.ID); err != nil {
			return SlashResult{Output: "Could not undo: " + err.Error()}
		}
		note := "the user undid this turn"
		if args != "" {
			note += ": " + args
		}
		updated, _ := c.App.Runner.RecordCorrection(sid, note)
		out := "Removed the last turn from the session history."
		if len(updated) > 0 {
			out += "\nUpdated skill(s) from the correction: " + strings.Join(updated, ", ")
		}
		return SlashResult{Output: out}
	case "/insights":
		return SlashResult{Output: c.insightsText()}
	default:
		return SlashResult{Output: fmt.Sprintf("Unknown command %s. Type /help for the list.", fields[0])}
	}
}

// EndSession runs the end-of-session memory review for the active session. It
// returns printable lines when facts were saved, or an empty string.
func (c *Chat) EndSession(ctx context.Context) string {
	if c.App == nil || c.App.Runner == nil || c.App.Memory == nil {
		return ""
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	facts, err := c.App.Runner.EndSession(rctx, c.CurrentSession())
	if err != nil || len(facts) == 0 {
		return ""
	}
	var b strings.Builder
	for _, f := range facts {
		fmt.Fprintf(&b, "[memory] saved %s/%s: %s\n", f.Kind, f.Key, f.Content)
	}
	return strings.TrimRight(b.String(), "\n")
}

func (c *Chat) helpText() string {
	var b strings.Builder
	b.WriteString("Commands:\n")
	for _, cmd := range SlashCommands {
		label := cmd.Name
		if cmd.Args != "" {
			label += " " + cmd.Args
		}
		fmt.Fprintf(&b, "  %-16s %s\n", label, cmd.Summary)
	}
	b.WriteString("\nKeys: Enter sends, Ctrl+J or Alt+Enter adds a new line, Tab completes commands, Up/Down shows history, Ctrl+C interrupts a running turn, Ctrl+D quits on an empty line.")
	return strings.TrimRight(b.String(), "\n")
}

func (c *Chat) skillsText(args string) string {
	if args != "" {
		sk, err := c.App.Skills.Get(args)
		if err != nil {
			return "Skill not found: " + args
		}
		return sk.Markdown()
	}
	list, _ := c.App.Skills.List()
	drafts, _ := c.App.Skills.Drafts()
	var b strings.Builder
	if len(list) == 0 {
		b.WriteString("No skills saved yet. Finish a complex task and accept the draft to create one.\n")
	}
	for _, sk := range list {
		fmt.Fprintf(&b, "- %s (v%d): %s", sk.Name, sk.Version, sk.Description)
		if len(sk.Keywords) > 0 {
			fmt.Fprintf(&b, "  [%s]", strings.Join(sk.Keywords, ", "))
		}
		b.WriteString("\n")
	}
	if len(drafts) > 0 {
		b.WriteString("\nDrafts waiting for review (use `trellis skills accept|edit|reject <name>`):\n")
		for _, d := range drafts {
			fmt.Fprintf(&b, "- %s: %s\n", d.Name, d.Description)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func (c *Chat) usageText() string {
	t, err := c.App.Store.Totals()
	if err != nil {
		return "Could not read usage: " + err.Error()
	}
	s, err := c.App.Store.SessionTotals(c.CurrentSession())
	if err != nil {
		return "Could not read usage: " + err.Error()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "All sessions: %d calls, %d prompt + %d completion = %d tokens\n", t.Calls, t.PromptTokens, t.CompletionTokens, t.TotalTokens)
	fmt.Fprintf(&b, "This session: %d calls, %d prompt + %d completion = %d tokens\n", s.Calls, s.PromptTokens, s.CompletionTokens, s.TotalTokens)
	return strings.TrimRight(b.String(), "\n")
}

func (c *Chat) insightsText() string {
	in, err := c.App.Insights()
	if err != nil {
		return "Could not build insights: " + err.Error()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Usage: %d calls, %d tokens (%d prompt, %d completion)\n", in.Totals.Calls, in.Totals.TotalTokens, in.Totals.PromptTokens, in.Totals.CompletionTokens)
	fmt.Fprintf(&b, "Sessions: %d  Messages: %d  Tool calls: %d  Memory facts: %d  Skills: %d\n", in.Counts.Sessions, in.Counts.Messages, in.Counts.ToolCalls, in.Counts.Memories, len(in.Skills))
	if len(in.Skills) > 0 {
		var parts []string
		for _, sk := range in.Skills {
			parts = append(parts, fmt.Sprintf("%s v%d", sk.Name, sk.Version))
		}
		b.WriteString("Skills: " + strings.Join(parts, ", ") + "\n")
	}
	if len(in.Drafts) > 0 {
		var parts []string
		for _, d := range in.Drafts {
			parts = append(parts, d.Name)
		}
		b.WriteString("Pending drafts: " + strings.Join(parts, ", ") + "\n")
	}
	if len(in.SkillOutcomes) > 0 {
		names := make([]string, 0, len(in.SkillOutcomes))
		for n := range in.SkillOutcomes {
			names = append(names, n)
		}
		sort.Strings(names)
		var parts []string
		for _, n := range names {
			var outs []string
			for k, v := range in.SkillOutcomes[n] {
				outs = append(outs, fmt.Sprintf("%s %d", k, v))
			}
			sort.Strings(outs)
			parts = append(parts, n+" ("+strings.Join(outs, ", ")+")")
		}
		b.WriteString("Skill use: " + strings.Join(parts, "; ") + "\n")
	}
	if len(in.ToolUsage) > 0 {
		var parts []string
		for i, tu := range in.ToolUsage {
			if i >= 6 {
				break
			}
			parts = append(parts, fmt.Sprintf("%s %d", tu.Name, tu.Count))
		}
		b.WriteString("Tools: " + strings.Join(parts, ", ") + "\n")
	}
	if len(in.Memories) > 0 {
		b.WriteString("Memory:\n")
		for i, m := range in.Memories {
			if i >= 12 {
				fmt.Fprintf(&b, "  ... and %d more\n", len(in.Memories)-i)
				break
			}
			fmt.Fprintf(&b, "  - [%s] %s: %s\n", m.Kind, m.Key, firstLine(m.Content, 100))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func firstLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "..."
	}
	return s
}

// ---------------------------------------------------------------------------
// Event printing helpers
// ---------------------------------------------------------------------------

// textStream tracks which steps already streamed deltas so the final text
// event is not printed twice.
type textStream struct {
	seen map[int]bool
}

func newTextStream() *textStream { return &textStream{seen: map[int]bool{}} }

// outputLines trims tool output for terminal display.
func outputLines(s string, maxLines, maxChars int) string {
	if maxLines <= 0 {
		maxLines = 12
	}
	if maxChars <= 0 {
		maxChars = 1200
	}
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > maxLines {
		extra := len(lines) - maxLines
		lines = append(lines[:maxLines], fmt.Sprintf("... (%d more lines)", extra))
	}
	out := strings.Join(lines, "\n")
	if r := []rune(out); len(r) > maxChars {
		out = string(r[:maxChars]) + "..."
	}
	return out
}

// ---------------------------------------------------------------------------
// Line mode
// ---------------------------------------------------------------------------

// LinePrinter prints agent events to a line-oriented writer. It is safe for
// concurrent use.
type LinePrinter struct {
	Out     interface{ Write([]byte) (int, error) }
	mu      sync.Mutex
	stream  *textStream
	midLine bool
}

// NewLinePrinter returns a LinePrinter writing to out.
func NewLinePrinter(out interface{ Write([]byte) (int, error) }) *LinePrinter {
	return &LinePrinter{Out: out, stream: newTextStream()}
}

func (p *LinePrinter) write(s string) {
	_, _ = p.Out.Write([]byte(s))
}

func (p *LinePrinter) newlineIfNeeded() {
	if p.midLine {
		p.write("\n")
		p.midLine = false
	}
}

// OnEvent prints one agent event.
func (p *LinePrinter) OnEvent(ev agent.Event) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch ev.Type {
	case agent.EventStep:
		// nothing to print; tool calls and text show progress
	case agent.EventTextDelta:
		if ev.Text != "" {
			p.write(ev.Text)
			p.midLine = !strings.HasSuffix(ev.Text, "\n")
			p.stream.seen[ev.Step] = true
		}
	case agent.EventText:
		if !p.stream.seen[ev.Step] && ev.Text != "" {
			p.write(ev.Text)
			p.midLine = !strings.HasSuffix(ev.Text, "\n")
		}
		p.newlineIfNeeded()
	case agent.EventToolStart:
		p.newlineIfNeeded()
		p.write(fmt.Sprintf("[%s] %s\n", ev.Tool, ev.Args))
	case agent.EventToolEnd:
		lines := outputLines(ev.Output, 10, 900)
		for _, l := range strings.Split(lines, "\n") {
			p.write("    " + l + "\n")
		}
	case agent.EventInfo:
		p.newlineIfNeeded()
		p.write("[trellis] " + ev.Text + "\n")
	case agent.EventSkillDraft:
		p.newlineIfNeeded()
		if ev.Draft != nil {
			p.write(fmt.Sprintf("[skill] %s\n", FormatSkillDraft(ev.Draft.Name, ev.Draft.Description, ev.Draft.Keywords, ev.Draft.Reason, true)))
		}
	case agent.EventMemory:
		p.newlineIfNeeded()
		for _, f := range ev.Facts {
			p.write(fmt.Sprintf("[memory] saved %s/%s: %s\n", f.Kind, f.Key, f.Content))
		}
	case agent.EventError:
		if ev.Err == nil {
			return
		}
		p.newlineIfNeeded()
		if errors.Is(ev.Err, agent.ErrInterrupted) {
			p.write("[interrupted]\n")
		} else {
			p.write("[error] " + ev.Err.Error() + "\n")
		}
	}
}

// FormatSkillDraft renders a one-block notice for a new skill draft.
func FormatSkillDraft(name, description string, keywords []string, reason string, _ bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "New skill drafted: %s\n", name)
	if description != "" {
		fmt.Fprintf(&b, "  %s\n", description)
	}
	if len(keywords) > 0 {
		fmt.Fprintf(&b, "  keywords: %s\n", strings.Join(keywords, ", "))
	}
	if reason != "" {
		fmt.Fprintf(&b, "  %s\n", reason)
	}
	b.WriteString("  Accept, edit or reject it: trellis skills accept|edit|reject " + name)
	return b.String()
}

// ApplyRuntimeApprover installs an approver for one turn and returns a
// restore function.
func ApplyRuntimeApprover(rt *tools.Runtime, a security.Approver) func() {
	prev := rt.SetApprover(a)
	return func() { rt.SetApprover(prev) }
}
