// Command trellis is the single binary: chat, non-interactive runs, skills,
// memory, cron, gateway, MCP, status page and evals.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/auzzybuilds/trellis/internal/agent"
	"github.com/auzzybuilds/trellis/internal/app"
	"github.com/auzzybuilds/trellis/internal/config"
	"github.com/auzzybuilds/trellis/internal/cron"
	"github.com/auzzybuilds/trellis/internal/evals"
	"github.com/auzzybuilds/trellis/internal/gateway"
	"github.com/auzzybuilds/trellis/internal/llm"
	"github.com/auzzybuilds/trellis/internal/security"
	"github.com/auzzybuilds/trellis/internal/server"
	"github.com/auzzybuilds/trellis/internal/skills"
	"github.com/auzzybuilds/trellis/internal/store"
	"github.com/auzzybuilds/trellis/internal/tui"
)

// version is overridable at build time with -ldflags "-X main.version=...".
var version = "1.0.0"

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

const usageText = `Trellis: a personal coding and assistant agent that grows its own skills,
remembers you, and reaches you where you chat.

Usage: trellis <command> [arguments]

Commands:
  chat                 Start the terminal chat (TUI; line mode when piped)
  run [flags] <task>   Run one task non-interactively (scripts and CI)
  skills <cmd>         list, show, edit, remove, accept, reject, drafts, versions
  memory <cmd>         list, add, update, forget, search, render
  search <query>       Search past sessions (full text)
  cron <cmd>           add, list, remove, run, log
  gateway              Run the messaging gateway and scheduler
  mcp <cmd>            list, add, remove, tools
  serve                Serve the status page on loopback with a token
  eval                 Run recorded fake-provider scenarios and print a report
  config               Show the config path and masked settings
  version              Print the version
  help                 Show this help

Run "trellis <command> -h" for command flags.
`

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stdout, usageText)
		return 0
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usageText)
		return 0
	case "version", "--version", "-v":
		fmt.Fprintln(stdout, "trellis "+version)
		return 0
	case "chat":
		return cmdChat(ctx, args[1:], stdin, stdout, stderr)
	case "run":
		return cmdRun(ctx, args[1:], stdout, stderr)
	case "skills":
		return cmdSkills(args[1:], stdout, stderr)
	case "memory":
		return cmdMemory(args[1:], stdout, stderr)
	case "search":
		return cmdSearch(args[1:], stdout, stderr)
	case "cron":
		return cmdCron(ctx, args[1:], stdout, stderr)
	case "gateway":
		return cmdGateway(ctx, args[1:], stdout, stderr)
	case "mcp":
		return cmdMCP(args[1:], stdout, stderr)
	case "serve":
		return cmdServe(ctx, args[1:], stdout, stderr)
	case "eval":
		return cmdEval(ctx, args[1:], stdout, stderr)
	case "config":
		return cmdConfig(stdout, stderr)
	default:
		fmt.Fprintf(stderr, "trellis: unknown command %q\n\n%s", args[0], usageText)
		return 2
	}
}

func loadApp(workspace string, maxSteps int) (*app.App, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(workspace) != "" {
		abs, err := filepath.Abs(workspace)
		if err != nil {
			return nil, err
		}
		cfg.Workspace = abs
	}
	if maxSteps > 0 {
		cfg.MaxSteps = maxSteps
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return app.Open(cfg)
}

func cmdChat(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("chat", flag.ContinueOnError)
	fs.SetOutput(stderr)
	line := fs.Bool("line", false, "force line mode even on a terminal")
	workspace := fs.String("workspace", "", "workspace directory")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	a, err := loadApp(*workspace, 0)
	if err != nil {
		fmt.Fprintln(stderr, "trellis:", err)
		return 1
	}
	defer a.Close()
	if *line {
		err = tui.RunLine(ctx, a, stdin, stdout)
	} else {
		err = tui.RunRaw(ctx, a)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(stderr, "trellis:", err)
		return 1
	}
	return 0
}

// ---------------------------------------------------------------------------
// run
// ---------------------------------------------------------------------------

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, " | ") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

type runJSON struct {
	SessionID    string         `json:"session_id"`
	Task         string         `json:"task,omitempty"`
	FinalText    string         `json:"final_text"`
	Steps        int            `json:"steps"`
	ToolCalls    int            `json:"tool_calls"`
	Usage        llm.Usage      `json:"usage"`
	SkillsUsed   []string       `json:"skills_used,omitempty"`
	DraftedSkill *skills.Skill  `json:"drafted_skill,omitempty"`
	MemorySaved  []store.Memory `json:"memory_saved,omitempty"`
	Error        string         `json:"error,omitempty"`
}

func cmdRun(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	session := fs.String("session", "run", "session id for continuity")
	yes := fs.Bool("yes", false, "approve commands that need approval")
	learn := fs.Bool("learn", false, "force a skill draft after a successful run")
	noLearn := fs.Bool("no-learn", false, "disable skill drafting")
	noMemory := fs.Bool("no-memory", false, "skip the memory review after this run")
	jsonOut := fs.Bool("json", false, "print a JSON result")
	quiet := fs.Bool("quiet", false, "print only the final answer")
	workspace := fs.String("workspace", "", "workspace directory")
	maxSteps := fs.Int("max-steps", 0, "override max steps")
	var parallel multiFlag
	fs.Var(&parallel, "parallel", "task to run in parallel (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() == 0 && len(parallel) == 0 {
		fmt.Fprintln(stderr, "usage: trellis run [flags] \"task\"   or   trellis run --parallel \"task 1\" --parallel \"task 2\"")
		return 2
	}
	a, err := loadApp(*workspace, *maxSteps)
	if err != nil {
		fmt.Fprintln(stderr, "trellis:", err)
		return 1
	}
	defer a.Close()
	restore := tui.ApplyRuntimeApprover(a.Runtime, security.FixedApprover{Allow: *yes})
	defer restore()

	if len(parallel) > 0 || fs.NArg() > 1 {
		tasks := append(append([]string(nil), fs.Args()...), parallel...)
		return runParallel(ctx, a, tasks, *session, *learn, *noLearn, *noMemory, *jsonOut, stdout, stderr)
	}
	task := strings.Join(fs.Args(), " ")
	opts := agent.TurnOptions{Platform: "cli", ForceLearn: *learn, DisableLearn: *noLearn, NoMemoryNudge: *noMemory}
	printer := tui.NewLinePrinter(stdout)
	if !*quiet && !*jsonOut {
		opts.OnEvent = printer.OnEvent
	}
	res, runErr := a.Runner.RunTurn(ctx, *session, task, opts)
	out := runJSON{SessionID: *session, Task: task}
	if res != nil {
		out.FinalText = res.FinalText
		out.Steps = res.Steps
		out.ToolCalls = res.ToolCalls
		out.Usage = res.Usage
		out.SkillsUsed = res.SkillsUsed
		out.DraftedSkill = res.DraftedSkill
		out.MemorySaved = res.MemorySaved
	}
	if runErr != nil {
		out.Error = runErr.Error()
	}
	if *jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
	} else if *quiet && res != nil {
		if res.FinalText != "" {
			fmt.Fprintln(stdout, res.FinalText)
		}
	}
	if runErr != nil {
		if *quiet || *jsonOut {
			fmt.Fprintln(stderr, "trellis:", runErr)
		}
		if errors.Is(runErr, agent.ErrInterrupted) {
			return 130
		}
		return 1
	}
	return 0
}

func runParallel(ctx context.Context, a *app.App, tasks []string, baseSession string, learn, noLearn, noMemory, jsonOut bool, stdout, stderr io.Writer) int {
	if len(tasks) > a.Cfg.MaxChildren {
		fmt.Fprintf(stderr, "trellis: %d parallel tasks exceeds max_children %d\n", len(tasks), a.Cfg.MaxChildren)
		return 2
	}
	results := make([]runJSON, len(tasks))
	var wg sync.WaitGroup
	stamp := time.Now().UTC().Format("20060102-150405")
	for i, task := range tasks {
		wg.Add(1)
		go func(i int, task string) {
			defer wg.Done()
			sid := fmt.Sprintf("%s-p%d-%s", baseSession, i+1, stamp)
			res, err := a.Runner.RunTurn(ctx, sid, task, agent.TurnOptions{
				Platform: "cli", ForceLearn: learn, DisableLearn: noLearn, NoMemoryNudge: noMemory,
			})
			r := runJSON{SessionID: sid, Task: task}
			if res != nil {
				r.FinalText = res.FinalText
				r.Steps = res.Steps
				r.ToolCalls = res.ToolCalls
				r.Usage = res.Usage
				r.SkillsUsed = res.SkillsUsed
				r.DraftedSkill = res.DraftedSkill
				r.MemorySaved = res.MemorySaved
			}
			if err != nil {
				r.Error = err.Error()
			}
			results[i] = r
		}(i, task)
	}
	wg.Wait()
	failed := false
	if jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(results)
	} else {
		for i, r := range results {
			fmt.Fprintf(stdout, "== task %d: %s ==\n", i+1, r.Task)
			if r.Error != "" {
				fmt.Fprintf(stdout, "error: %s\n", r.Error)
				failed = true
			} else {
				fmt.Fprintln(stdout, r.FinalText)
			}
			if i < len(results)-1 {
				fmt.Fprintln(stdout)
			}
		}
	}
	for _, r := range results {
		if r.Error != "" {
			failed = true
		}
	}
	if failed {
		return 1
	}
	return 0
}

// ---------------------------------------------------------------------------
// skills
// ---------------------------------------------------------------------------

func cmdSkills(args []string, stdout, stderr io.Writer) int {
	sub := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = args[0]
		args = args[1:]
	}
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(stderr, "trellis:", err)
		return 1
	}
	mgr := skills.New(cfg.SkillsDir())
	switch sub {
	case "list":
		list, err := mgr.List()
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		if len(list) == 0 {
			fmt.Fprintln(stdout, "No skills saved yet.")
		} else {
			fmt.Fprintf(stdout, "%-28s %-7s %s\n", "NAME", "VERSION", "DESCRIPTION")
			for _, sk := range list {
				fmt.Fprintf(stdout, "%-28s v%-6d %s\n", sk.Name, sk.Version, sk.Description)
				if len(sk.Keywords) > 0 {
					fmt.Fprintf(stdout, "%-28s %-7s keywords: %s\n", "", "", strings.Join(sk.Keywords, ", "))
				}
			}
		}
		if drafts, _ := mgr.Drafts(); len(drafts) > 0 {
			fmt.Fprintln(stdout, "\nDrafts waiting for review:")
			for _, d := range drafts {
				fmt.Fprintf(stdout, "  %s: %s (%s)\n", d.Name, d.Description, d.Reason)
			}
		}
		for _, p := range mgr.Problems() {
			fmt.Fprintln(stderr, "trellis: warning:", p)
		}
	case "drafts":
		drafts, err := mgr.Drafts()
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		if len(drafts) == 0 {
			fmt.Fprintln(stdout, "No drafts waiting for review.")
			return 0
		}
		for _, d := range drafts {
			fmt.Fprintf(stdout, "%s\n  description: %s\n  keywords: %s\n  reason: %s\n  file: %s\n\n", d.Name, d.Description, strings.Join(d.Keywords, ", "), d.Reason, filepath.Join(cfg.SkillsDir(), ".drafts", d.Name+".md"))
		}
	case "show":
		if len(args) < 1 {
			fmt.Fprintln(stderr, "usage: trellis skills show <name>")
			return 2
		}
		sk, err := mgr.Get(args[0])
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		fmt.Fprint(stdout, sk.Markdown())
	case "edit":
		if len(args) < 1 {
			fmt.Fprintln(stderr, "usage: trellis skills edit <name>")
			return 2
		}
		name := args[0]
		_, draftErr := mgr.GetDraft(name)
		isDraft := draftErr == nil
		var path string
		var oldRaw []byte
		if isDraft {
			path = filepath.Join(cfg.SkillsDir(), ".drafts", name+".md")
		} else {
			sk, err := mgr.Get(name)
			if err != nil {
				fmt.Fprintln(stderr, "trellis:", err)
				return 1
			}
			path = filepath.Join(cfg.SkillsDir(), sk.Name, "SKILL.md")
		}
		oldRaw, _ = os.ReadFile(path)
		restore := func() {
			if len(oldRaw) > 0 {
				_ = os.WriteFile(path, oldRaw, 0o600)
			}
		}
		editor := strings.TrimSpace(os.Getenv("VISUAL"))
		if editor == "" {
			editor = strings.TrimSpace(os.Getenv("EDITOR"))
		}
		if editor == "" {
			fmt.Fprintln(stderr, "trellis: set $EDITOR (or $VISUAL) to edit skills; you can also edit the file directly:", path)
			return 1
		}
		parts := strings.Fields(editor)
		cmd := exec.Command(parts[0], append(parts[1:], path)...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, stdout, stderr
		if err := cmd.Run(); err != nil {
			fmt.Fprintln(stderr, "trellis: editor failed:", err)
			return 1
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		if isDraft {
			sk, err := mgr.UpdateDraft(name, string(raw))
			if err != nil {
				restore()
				fmt.Fprintln(stderr, "trellis: draft is not valid, nothing saved:", err)
				return 1
			}
			fmt.Fprintf(stdout, "Saved draft %s. Accept it with: trellis skills accept %s\n", sk.Name, sk.Name)
			return 0
		}
		sk, err := skills.ParseMarkdown(string(raw))
		if err != nil {
			restore()
			fmt.Fprintln(stderr, "trellis: edited skill is not valid, nothing saved:", err)
			return 1
		}
		if sk.Name != name {
			restore()
			fmt.Fprintf(stderr, "trellis: the name in front matter must stay %q, nothing saved\n", name)
			return 1
		}
		// Restore the original file so Save archives the old version rather
		// than the edited text.
		if err := os.WriteFile(path, oldRaw, 0o600); err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		saved, err := mgr.Save(sk, "edited manually")
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		fmt.Fprintf(stdout, "Saved %s as v%d.\n", saved.Name, saved.Version)
	case "remove", "rm", "delete":
		if len(args) < 1 {
			fmt.Fprintln(stderr, "usage: trellis skills remove <name>")
			return 2
		}
		if err := mgr.Remove(args[0]); err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		fmt.Fprintf(stdout, "Removed skill %s.\n", args[0])
	case "accept":
		if len(args) < 1 {
			fmt.Fprintln(stderr, "usage: trellis skills accept <name>")
			return 2
		}
		sk, err := mgr.AcceptDraft(args[0])
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		fmt.Fprintf(stdout, "Accepted %s as v%d.\n", sk.Name, sk.Version)
	case "reject":
		if len(args) < 1 {
			fmt.Fprintln(stderr, "usage: trellis skills reject <name>")
			return 2
		}
		if err := mgr.RejectDraft(args[0]); err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		fmt.Fprintf(stdout, "Rejected and removed draft %s.\n", args[0])
	case "versions":
		if len(args) < 1 {
			fmt.Fprintln(stderr, "usage: trellis skills versions <name>")
			return 2
		}
		vers, err := mgr.Versions(args[0])
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		for _, v := range vers {
			fmt.Fprintf(stdout, "v%-4d %s  %s\n", v.Version, v.UpdatedAt.Format("2006-01-02 15:04"), v.Note)
		}
	case "history", "version":
		if len(args) < 2 {
			fmt.Fprintln(stderr, "usage: trellis skills history <name> <version>")
			return 2
		}
		var n int
		if _, err := fmt.Sscanf(args[1], "%d", &n); err != nil || n < 1 {
			fmt.Fprintln(stderr, "trellis: version must be a positive number")
			return 2
		}
		raw, err := mgr.GetVersion(args[0], n)
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		fmt.Fprint(stdout, raw)
	default:
		fmt.Fprintf(stderr, "trellis skills: unknown subcommand %q (use list, show, edit, remove, accept, reject, drafts, versions, history)\n", sub)
		return 2
	}
	return 0
}

// ---------------------------------------------------------------------------
// memory and search
// ---------------------------------------------------------------------------

func cmdMemory(args []string, stdout, stderr io.Writer) int {
	sub := "list"
	if len(args) > 0 {
		sub = args[0]
		args = args[1:]
	}
	a, err := loadApp("", 0)
	if err != nil {
		fmt.Fprintln(stderr, "trellis:", err)
		return 1
	}
	defer a.Close()
	switch sub {
	case "list":
		kind := ""
		if len(args) > 0 {
			kind = args[0]
		}
		facts, err := a.Memory.List(kind)
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		if len(facts) == 0 {
			fmt.Fprintln(stdout, "No memory facts saved.")
			return 0
		}
		for _, f := range facts {
			fmt.Fprintf(stdout, "[%s] %s: %s\n", f.Kind, f.Key, f.Content)
		}
	case "add":
		if len(args) < 3 {
			fmt.Fprintln(stderr, "usage: trellis memory add <user|work> <key> <content...>")
			return 2
		}
		mem, err := a.Memory.Add(args[0], args[1], strings.Join(args[2:], " "))
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		fmt.Fprintf(stdout, "Saved %s/%s: %s\n", mem.Kind, mem.Key, mem.Content)
	case "update":
		if len(args) < 3 {
			fmt.Fprintln(stderr, "usage: trellis memory update <user|work> <key> <content...>")
			return 2
		}
		if _, err := a.Memory.Update(args[0], args[1], strings.Join(args[2:], " ")); err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		fmt.Fprintf(stdout, "Updated %s/%s.\n", args[0], args[1])
	case "forget":
		if len(args) < 2 {
			fmt.Fprintln(stderr, "usage: trellis memory forget <user|work> <key>")
			return 2
		}
		ok, err := a.Memory.Forget(args[0], args[1])
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		if !ok {
			fmt.Fprintf(stdout, "No fact found for %s/%s.\n", args[0], args[1])
			return 0
		}
		fmt.Fprintf(stdout, "Forgot %s/%s.\n", args[0], args[1])
	case "search":
		if len(args) < 1 {
			fmt.Fprintln(stderr, "usage: trellis memory search <query>")
			return 2
		}
		q := strings.Join(args, " ")
		hits, err := a.Memory.Search(q, 20)
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		if len(hits) == 0 {
			fmt.Fprintln(stdout, "No matching memory facts.")
			return 0
		}
		for _, h := range hits {
			fmt.Fprintf(stdout, "[%s] %s: %s\n", h.Kind, h.Key, h.Content)
		}
	case "render":
		if err := a.Memory.Render(); err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		fmt.Fprintf(stdout, "Rendered %s and %s.\n", a.Memory.USERMDPath(), a.Memory.MEMORYMDPath())
	default:
		fmt.Fprintf(stderr, "trellis memory: unknown subcommand %q (use list, add, update, forget, search, render)\n", sub)
		return 2
	}
	return 0
}

func cmdSearch(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	fs.SetOutput(stderr)
	limit := fs.Int("limit", 10, "maximum hits")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(stderr, "usage: trellis search <query>")
		return 2
	}
	a, err := loadApp("", 0)
	if err != nil {
		fmt.Fprintln(stderr, "trellis:", err)
		return 1
	}
	defer a.Close()
	hits, summaries, err := a.Memory.SearchSessions(strings.Join(fs.Args(), " "), *limit, true)
	if err != nil {
		fmt.Fprintln(stderr, "trellis:", err)
		return 1
	}
	if len(hits) == 0 {
		fmt.Fprintln(stdout, "No matching sessions.")
		return 0
	}
	lastSession := ""
	for _, h := range hits {
		title := h.SessionTitle
		if title == "" {
			title = "(untitled)"
		}
		fmt.Fprintf(stdout, "%s  [%s]  session %s (%s, %s)\n", h.SessionID, h.Role, h.SessionID, title, h.CreatedAt.Format("2006-01-02 15:04"))
		fmt.Fprintf(stdout, "  %s\n", strings.ReplaceAll(h.Snippet, "\n", " "))
		if s := summaries[h.SessionID]; s != "" && h.SessionID != lastSession {
			fmt.Fprintf(stdout, "  summary: %s\n", s)
			lastSession = h.SessionID
		}
	}
	return 0
}

// ---------------------------------------------------------------------------
// cron
// ---------------------------------------------------------------------------

func cmdCron(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	sub := "list"
	if len(args) > 0 {
		sub = args[0]
		args = args[1:]
	}
	fs := flag.NewFlagSet("cron "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	switch sub {
	case "add":
		schedule := fs.String("schedule", "", "5-field cron expression (or @hourly, @daily, ...)")
		prompt := fs.String("prompt", "", "prompt to run")
		skill := fs.String("skill", "", "skill to run")
		deliver := fs.String("deliver", "local", "delivery target: local, telegram:<chat>, discord:<channel>, webhook:<name>")
		missed := fs.String("missed", "inherit", "missed run policy: inherit, run or skip")
		id := fs.String("id", "", "job id (default random)")
		if err := fs.Parse(args); err != nil {
			return 2
		}
		a, err := loadApp("", 0)
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		defer a.Close()
		sched, err := cron.New(cron.Options{Store: a.Store, Missed: a.Cfg.Cron.Missed, LogPath: a.Cfg.CronLogPath()})
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		job, err := sched.Add(store.CronJob{Schedule: *schedule, Prompt: *prompt, Skill: *skill, Deliver: *deliver, Missed: *missed, ID: *id})
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		fmt.Fprintf(stdout, "Added job %s\n  schedule: %s\n  next run: %s\n  deliver: %s\n", job.ID, job.Schedule, job.NextRun.Format(time.RFC3339), job.Deliver)
	case "list":
		a, err := loadApp("", 0)
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		defer a.Close()
		jobs, err := a.Store.ListCronJobs()
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		if len(jobs) == 0 {
			fmt.Fprintln(stdout, "No cron jobs.")
			return 0
		}
		for _, j := range jobs {
			what := j.Prompt
			if j.Skill != "" {
				what = "skill:" + j.Skill + " " + j.Prompt
			}
			next := "-"
			if !j.NextRun.IsZero() {
				next = j.NextRun.Local().Format("2006-01-02 15:04")
			}
			last := "-"
			if !j.LastRun.IsZero() {
				last = j.LastRun.Local().Format("2006-01-02 15:04")
			}
			state := "enabled"
			if !j.Enabled {
				state = "disabled"
			}
			fmt.Fprintf(stdout, "%s  %-16s  %-8s  deliver=%-16s next=%s last=%s  %s\n", j.ID, j.Schedule, state, j.Deliver, next, last, what)
		}
	case "remove", "rm":
		if len(args) < 1 {
			fmt.Fprintln(stderr, "usage: trellis cron remove <id>")
			return 2
		}
		a, err := loadApp("", 0)
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		defer a.Close()
		ok, err := a.Store.RemoveCronJob(args[0])
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		if !ok {
			fmt.Fprintf(stderr, "trellis: job %q not found\n", args[0])
			return 1
		}
		fmt.Fprintf(stdout, "Removed job %s.\n", args[0])
	case "run":
		if len(args) < 1 {
			fmt.Fprintln(stderr, "usage: trellis cron run <id>")
			return 2
		}
		a, err := loadApp("", 0)
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		defer a.Close()
		delivery := gateway.NewDelivery(a.Cfg.Gateway, nil, a.Cfg.CronLogPath())
		sched, err := cron.New(cron.Options{Store: a.Store, Missed: a.Cfg.Cron.Missed, Now: time.Now, LogPath: a.Cfg.CronLogPath(), Exec: a.CronExecutor(), Deliver: delivery.Deliver})
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		out, err := sched.RunNow(ctx, args[0])
		if out != "" {
			fmt.Fprintln(stdout, out)
		}
		if err != nil {
			fmt.Fprintln(stderr, "trellis: job failed:", err)
			return 1
		}
	case "log":
		limit := 20
		if len(args) > 0 {
			n, err := strconv.Atoi(args[0])
			if err != nil || n < 1 {
				fmt.Fprintln(stderr, "usage: trellis cron log [limit]")
				return 2
			}
			limit = n
		}
		a, err := loadApp("", 0)
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		defer a.Close()
		runs, err := a.Store.ListCronRuns("", limit)
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		if len(runs) == 0 {
			fmt.Fprintln(stdout, "No cron runs yet.")
			return 0
		}
		for _, r := range runs {
			status := "ok"
			if !r.OK {
				status = "FAILED"
			}
			line := strings.ReplaceAll(strings.TrimSpace(r.Output), "\n", " ")
			if rs := []rune(line); len(rs) > 160 {
				line = string(rs[:160]) + "..."
			}
			fmt.Fprintf(stdout, "%s  %s  %-6s  %s\n", r.StartedAt.Local().Format("2006-01-02 15:04:05"), r.JobID, status, line)
		}
	default:
		fmt.Fprintf(stderr, "trellis cron: unknown subcommand %q (use add, list, remove, run, log)\n", sub)
		return 2
	}
	return 0
}

// ---------------------------------------------------------------------------
// gateway
// ---------------------------------------------------------------------------

func cmdGateway(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gateway", flag.ContinueOnError)
	fs.SetOutput(stderr)
	workspace := fs.String("workspace", "", "workspace directory")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	a, err := loadApp(*workspace, 0)
	if err != nil {
		fmt.Fprintln(stderr, "trellis:", err)
		return 1
	}
	defer a.Close()
	gc := a.Cfg.Gateway
	if !gc.Telegram.Enabled && !gc.Discord.Enabled && len(gc.Webhooks) == 0 {
		fmt.Fprintln(stderr, "trellis: gateway has no enabled adapters; enable gateway.telegram, gateway.discord or gateway.webhooks in config")
		return 1
	}
	// Remote chats never get an interactive approval prompt: "ask" becomes
	// "deny" unless the policy allows the command explicitly.
	a.Runtime.SetApprover(security.FixedApprover{Allow: false})
	gw, err := gateway.NewGateway(a.Cfg, a.Runner, a.Store, a.Memory, nil, nil)
	if err != nil {
		fmt.Fprintln(stderr, "trellis:", err)
		return 1
	}
	if err := gw.Listen(); err != nil {
		fmt.Fprintln(stderr, "trellis:", err)
		return 1
	}
	sched, err := cron.New(cron.Options{Store: a.Store, Missed: a.Cfg.Cron.Missed, LogPath: a.Cfg.CronLogPath(), Exec: a.CronExecutor(), Deliver: gw.Deliver})
	if err != nil {
		fmt.Fprintln(stderr, "trellis:", err)
		return 1
	}
	fmt.Fprintf(stdout, "Trellis gateway listening on http://%s\n", gw.Addr())
	if gc.Telegram.Enabled {
		if gc.Telegram.Poll || gc.Telegram.WebhookSecret == "" {
			fmt.Fprintln(stdout, "  telegram: polling")
		} else {
			fmt.Fprintln(stdout, "  telegram: webhook at /webhook/telegram")
		}
	}
	if gc.Discord.Enabled {
		fmt.Fprintln(stdout, "  discord: enabled")
	}
	for name := range gc.Webhooks {
		fmt.Fprintf(stdout, "  webhook %s: /webhook/%s\n", name, name)
	}
	gctx, gcancel := context.WithCancel(ctx)
	schedDone := make(chan struct{})
	go func() {
		defer close(schedDone)
		_ = sched.Start(gctx)
	}()
	runErr := gw.Run(ctx)
	// Stop the scheduler and wait for running jobs before a.Close() closes
	// the database.
	gcancel()
	<-schedDone
	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		fmt.Fprintln(stderr, "trellis:", runErr)
		return 1
	}
	return 0
}

// ---------------------------------------------------------------------------
// mcp
// ---------------------------------------------------------------------------

func cmdMCP(args []string, stdout, stderr io.Writer) int {
	sub := "list"
	if len(args) > 0 {
		sub = args[0]
		args = args[1:]
	}
	switch sub {
	case "list":
		a, err := loadApp("", 0)
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		defer a.Close()
		connected := map[string]app.MCPStatus{}
		for _, st := range a.MCPServers() {
			connected[st.Name] = st
		}
		if len(a.Cfg.MCP) == 0 {
			fmt.Fprintln(stdout, "No MCP servers configured. Add one with: trellis mcp add <name> --command <cmd> [--arg ...]")
			return 0
		}
		for _, sc := range a.Cfg.MCP {
			state := "enabled"
			if sc.Disabled {
				state = "disabled"
			}
			fmt.Fprintf(stdout, "%s (%s): %s %s\n", sc.Name, state, sc.Command, strings.Join(sc.Args, " "))
			if st, ok := connected[sc.Name]; ok {
				if st.Error != "" {
					fmt.Fprintf(stdout, "  error: %s\n", st.Error)
					continue
				}
				if len(st.Tools) == 0 {
					fmt.Fprintln(stdout, "  tools: none")
				}
				for _, t := range st.Tools {
					fmt.Fprintf(stdout, "  tool: %s\n", t)
				}
			}
		}
	case "add":
		fs := flag.NewFlagSet("mcp add", flag.ContinueOnError)
		fs.SetOutput(stderr)
		command := fs.String("command", "", "server command to run")
		var argFlags, envFlags multiFlag
		fs.Var(&argFlags, "arg", "argument for the server command (repeatable)")
		fs.Var(&envFlags, "env", "environment variable KEY=VALUE for the server (repeatable)")
		// Accept the name both before and after the flags: flag parsing stops at
		// the first positional argument, so pull the name out and parse the rest.
		usage := func() int {
			fmt.Fprintln(stderr, "usage: trellis mcp add <name> --command <cmd> [--arg <a> ...] [--env K=V ...]")
			return 2
		}
		if err := fs.Parse(args); err != nil {
			return 2
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return usage()
		}
		name := strings.TrimSpace(rest[0])
		if strings.HasPrefix(name, "-") {
			return usage()
		}
		if err := fs.Parse(rest[1:]); err != nil {
			return 2
		}
		if fs.NArg() != 0 {
			return usage()
		}
		if name == "" || strings.ContainsAny(name, " \t\n/") {
			fmt.Fprintln(stderr, "trellis: server name must not be empty or contain spaces or slashes")
			return 2
		}
		if strings.TrimSpace(*command) == "" {
			fmt.Fprintln(stderr, "trellis: --command is required")
			return 2
		}
		cfg, err := config.Load()
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		entry := config.MCPServerConfig{Name: name, Command: *command, Args: []string(argFlags)}
		if len(envFlags) > 0 {
			entry.Env = map[string]string{}
			for _, kv := range envFlags {
				k, v, ok := strings.Cut(kv, "=")
				if !ok || strings.TrimSpace(k) == "" {
					fmt.Fprintf(stderr, "trellis: --env value %q must be KEY=VALUE\n", kv)
					return 2
				}
				entry.Env[k] = v
			}
		}
		out := cfg.MCP[:0]
		for _, existing := range cfg.MCP {
			if existing.Name != name {
				out = append(out, existing)
			}
		}
		cfg.MCP = append(out, entry)
		if err := cfg.Save(); err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		fmt.Fprintf(stdout, "Added MCP server %q. Run `trellis mcp list` to connect and list its tools.\n", name)
	case "remove", "rm":
		if len(args) < 1 {
			fmt.Fprintln(stderr, "usage: trellis mcp remove <name>")
			return 2
		}
		cfg, err := config.Load()
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		var out []config.MCPServerConfig
		found := false
		for _, sc := range cfg.MCP {
			if sc.Name == args[0] {
				found = true
				continue
			}
			out = append(out, sc)
		}
		if !found {
			fmt.Fprintf(stderr, "trellis: no MCP server named %q\n", args[0])
			return 1
		}
		cfg.MCP = out
		if err := cfg.Save(); err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		fmt.Fprintf(stdout, "Removed MCP server %q.\n", args[0])
	case "tools":
		a, err := loadApp("", 0)
		if err != nil {
			fmt.Fprintln(stderr, "trellis:", err)
			return 1
		}
		defer a.Close()
		filter := ""
		if len(args) > 0 {
			filter = args[0]
		}
		count := 0
		for _, name := range a.Registry.Names() {
			if !strings.HasPrefix(name, app.ToolPrefix) {
				continue
			}
			if filter != "" && !strings.HasPrefix(name, app.ToolPrefix+filter+"__") {
				continue
			}
			tool, _ := a.Registry.Get(name)
			spec := tool.Spec()
			fmt.Fprintf(stdout, "%s\n  %s\n", spec.Name, spec.Description)
			count++
		}
		if count == 0 {
			fmt.Fprintln(stdout, "No MCP tools discovered.")
		}
	default:
		fmt.Fprintf(stderr, "trellis mcp: unknown subcommand %q (use list, add, remove, tools)\n", sub)
		return 2
	}
	return 0
}

// ---------------------------------------------------------------------------
// serve, eval, config
// ---------------------------------------------------------------------------

func cmdServe(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", "", "listen address (loopback only unless --allow-remote)")
	token := fs.String("token", "", "API token (default: config value or a random token)")
	allowRemote := fs.Bool("allow-remote", false, "allow listening on a non-loopback address")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	a, err := loadApp("", 0)
	if err != nil {
		fmt.Fprintln(stderr, "trellis:", err)
		return 1
	}
	defer a.Close()
	listen := *addr
	if listen == "" {
		listen = a.Cfg.Serve.Addr
	}
	if listen == "" {
		listen = "127.0.0.1:8787"
	}
	if !*allowRemote && !server.IsLoopbackAddr(listen) {
		fmt.Fprintf(stderr, "trellis: refusing to listen on non-loopback address %q without --allow-remote\n", listen)
		return 2
	}
	tok := *token
	if tok == "" {
		tok = a.Cfg.Serve.Token
	}
	srv, err := server.New(a, tok)
	if err != nil {
		fmt.Fprintln(stderr, "trellis:", err)
		return 1
	}
	displayAddr := listen
	if strings.HasPrefix(displayAddr, ":") {
		displayAddr = "127.0.0.1" + displayAddr
	}
	fmt.Fprintf(stdout, "Trellis status page: http://%s/?token=%s\n", displayAddr, srv.Token())
	fmt.Fprintln(stdout, "The token is required for every API call. Press Ctrl+C to stop.")
	if err := srv.Run(ctx, listen, *allowRemote); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(stderr, "trellis:", err)
		return 1
	}
	return 0
}

func cmdEval(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "print the report as JSON")
	only := fs.String("scenario", "", "run only this scenario id")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	scenarios := evals.Builtin()
	if *only != "" {
		var filtered []evals.Scenario
		for _, sc := range scenarios {
			if sc.ID == *only {
				filtered = append(filtered, sc)
			}
		}
		if len(filtered) == 0 {
			fmt.Fprintf(stderr, "trellis eval: no scenario with id %q\n", *only)
			return 2
		}
		scenarios = filtered
	}
	rep, err := evals.Run(ctx, evals.Options{Scenarios: scenarios})
	if err != nil {
		fmt.Fprintln(stderr, "trellis:", err)
		return 1
	}
	if *jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	} else {
		fmt.Fprint(stdout, evals.FormatReport(rep))
	}
	if rep.Passed < rep.Tasks {
		return 1
	}
	return 0
}

func cmdConfig(stdout, stderr io.Writer) int {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(stderr, "trellis:", err)
		return 1
	}
	raw, _ := json.MarshalIndent(cfg.Masked(), "", "  ")
	fmt.Fprintf(stdout, "# %s\n%s\n", config.Path(cfg.DataDir), raw)
	return 0
}
