// Package evals runs recorded fake-provider scenarios against the real agent
// loop and reports pass rate, tool calls per task and skill reuse. Scenarios
// are deterministic and need no network, so the benchmark table in the README
// can be reproduced with `trellis eval` or scripts/run-evals.sh.
package evals

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/auzzybuilds/trellis/internal/agent"
	"github.com/auzzybuilds/trellis/internal/app"
	"github.com/auzzybuilds/trellis/internal/config"
	"github.com/auzzybuilds/trellis/internal/provider"
	"github.com/auzzybuilds/trellis/internal/security"
)

// Check is one pass/fail assertion about a run.
type Check struct {
	Type string `json:"type"` // final_contains, final_not_contains, file_exists, file_equals, file_contains, file_not_exists, tool_called, tool_not_called, max_tool_calls, min_tool_calls, skill_drafted, no_skill_drafted
	Path string `json:"path,omitempty"`
	Text string `json:"text,omitempty"`
	Name string `json:"name,omitempty"`
	Num  int    `json:"num,omitempty"`
}

// Scenario is one recorded fake-provider task, optionally followed by a
// similar second task that should reuse the drafted skill.
type Scenario struct {
	ID                  string                `json:"id"`
	Name                string                `json:"name"`
	Prompt              string                `json:"prompt"`
	Seed                map[string]string     `json:"seed,omitempty"`
	Steps               []provider.ScriptStep `json:"steps"`
	Final               string                `json:"final,omitempty"`
	Skill               string                `json:"skill,omitempty"`
	Checks              []Check               `json:"checks"`
	MinStepsForLearning int                   `json:"min_steps_for_learning,omitempty"`
	ReusePrompt         string                `json:"reuse_prompt,omitempty"`
	ReuseSeed           map[string]string     `json:"reuse_seed,omitempty"`
	ReuseSteps          []provider.ScriptStep `json:"reuse_steps,omitempty"`
	ReuseFinal          string                `json:"reuse_final,omitempty"`
	ReuseChecks         []Check               `json:"reuse_checks,omitempty"`
	ReuseSkill          string                `json:"reuse_skill,omitempty"` // expected skill name; defaults to the drafted skill
}

// Result is the outcome of one scenario.
type Result struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Passed         bool     `json:"passed"`
	Failures       []string `json:"failures,omitempty"`
	ToolCalls      int      `json:"tool_calls"`
	Steps          int      `json:"steps"`
	DraftedSkill   string   `json:"drafted_skill,omitempty"`
	SkillMatched   bool     `json:"skill_matched"`
	ReuseRun       bool     `json:"reuse_run"`
	ReusePassed    bool     `json:"reuse_passed"`
	ReuseToolCalls int      `json:"reuse_tool_calls"`
	Final          string   `json:"final,omitempty"`
	DurationMS     int64    `json:"duration_ms"`
}

// Report aggregates scenario results.
type Report struct {
	Tasks          int      `json:"tasks"`
	Passed         int      `json:"passed"`
	PassRate       float64  `json:"pass_rate"`
	TotalToolCalls int      `json:"total_tool_calls"`
	AvgToolCalls   float64  `json:"avg_tool_calls"`
	SkillsDrafted  int      `json:"skills_drafted"`
	ReuseCases     int      `json:"reuse_cases"`
	Reused         int      `json:"reused"`
	ReuseRate      float64  `json:"reuse_rate"`
	Results        []Result `json:"results"`
}

// Builtin returns the recorded scenarios shipped with Trellis.
func Builtin() []Scenario {
	return []Scenario{
		{
			ID: "readme-writer", Name: "Write and verify a README",
			Prompt: "Create a README.md for this project with a title and a Usage section, then verify the file.",
			Steps: []provider.ScriptStep{
				{ToolCalls: []provider.ScriptCall{{Name: "todo", Arguments: mustRaw(map[string]any{"todos": []map[string]string{
					{"content": "Write README.md", "status": "in_progress"},
					{"content": "Verify README.md", "status": "pending"},
				}})}}},
				{ToolCalls: []provider.ScriptCall{{Name: "write_file", Arguments: mustRaw(map[string]string{
					"path": "README.md", "content": "# Sample Project\n\nA small demo project.\n\n## Usage\n\nRun `go run .` to start it.\n",
				})}}},
				{ToolCalls: []provider.ScriptCall{{Name: "read_file", Arguments: mustRaw(map[string]string{"path": "README.md"})}}},
				{Text: "Created README.md with a title and a Usage section, and verified its contents."},
			},
			Checks: []Check{
				{Type: "file_contains", Path: "README.md", Text: "# Sample Project"},
				{Type: "file_contains", Path: "README.md", Text: "## Usage"},
				{Type: "final_contains", Text: "README.md"},
				{Type: "tool_called", Name: "write_file"},
				{Type: "tool_called", Name: "read_file"},
				{Type: "tool_called", Name: "todo"},
			},
			Skill:       "---\nname: readme-writer\ndescription: Write a short README with a title and a Usage section, then verify it\nkeywords: readme, documentation, usage\nversion: 1\n---\n\n# README writer\n\n## Steps\n1. Create README.md with a clear title and one-line summary.\n2. Add a Usage section with the command to run the project.\n3. Read the file back and confirm both sections exist.\n",
			ReusePrompt: "Write a README for the docs folder with a title and a Usage section.",
			ReuseSteps: []provider.ScriptStep{
				{ToolCalls: []provider.ScriptCall{{Name: "write_file", Arguments: mustRaw(map[string]string{
					"path": "docs/README.md", "content": "# Docs\n\n## Usage\n\nOpen the guides in this folder.\n",
				})}}},
				{ToolCalls: []provider.ScriptCall{{Name: "read_file", Arguments: mustRaw(map[string]string{"path": "docs/README.md"})}}},
				{Text: "Wrote docs/README.md with a title and Usage section."},
			},
			ReuseChecks: []Check{
				{Type: "file_contains", Path: "docs/README.md", Text: "## Usage"},
				{Type: "final_contains", Text: "docs/README.md"},
			},
		},
		{
			ID: "typo-fix", Name: "Fix a typo in a note",
			Prompt: "Fix the typo in notes.txt and tell me what changed.",
			Seed:   map[string]string{"notes.txt": "Teh cat sat on the mat.\n"},
			Steps: []provider.ScriptStep{
				{ToolCalls: []provider.ScriptCall{{Name: "read_file", Arguments: mustRaw(map[string]string{"path": "notes.txt"})}}},
				{ToolCalls: []provider.ScriptCall{{Name: "edit_file", Arguments: mustRaw(map[string]string{"path": "notes.txt", "old": "Teh", "new": "The"})}}},
				{Text: "Fixed the typo in notes.txt: 'Teh' is now 'The'."},
			},
			Checks: []Check{
				{Type: "file_equals", Path: "notes.txt", Text: "The cat sat on the mat.\n"},
				{Type: "tool_called", Name: "edit_file"},
				{Type: "final_contains", Text: "notes.txt"},
			},
			Skill:       "---\nname: typo-fix\ndescription: Find and fix a small spelling typo in a text file\nkeywords: typo, spelling, fix\nversion: 1\n---\n\n# Typo fix\n\n## Steps\n1. Read the whole file first.\n2. Use edit_file with the exact misspelled word and the correction.\n3. Say what changed.\n",
			ReusePrompt: "Fix the spelling typo in memo.txt.",
			ReuseSeed:   map[string]string{"memo.txt": "Please recieve this memo.\n"},
			ReuseSteps: []provider.ScriptStep{
				{ToolCalls: []provider.ScriptCall{{Name: "read_file", Arguments: mustRaw(map[string]string{"path": "memo.txt"})}}},
				{ToolCalls: []provider.ScriptCall{{Name: "edit_file", Arguments: mustRaw(map[string]string{"path": "memo.txt", "old": "recieve", "new": "receive"})}}},
				{Text: "Fixed memo.txt: 'recieve' is now 'receive'."},
			},
			ReuseChecks: []Check{
				{Type: "file_contains", Path: "memo.txt", Text: "receive"},
				{Type: "file_not_contains", Path: "memo.txt", Text: "recieve"},
			},
		},
		{
			ID: "config-port", Name: "Change a port in a config file",
			Prompt: "Change the port in app.conf from 3000 to 8080 and show me the result.",
			Seed:   map[string]string{"app.conf": "host=localhost\nport=3000\n"},
			Steps: []provider.ScriptStep{
				{ToolCalls: []provider.ScriptCall{{Name: "read_file", Arguments: mustRaw(map[string]string{"path": "app.conf"})}}},
				{ToolCalls: []provider.ScriptCall{{Name: "edit_file", Arguments: mustRaw(map[string]string{"path": "app.conf", "old": "port=3000", "new": "port=8080"})}}},
				{ToolCalls: []provider.ScriptCall{{Name: "read_file", Arguments: mustRaw(map[string]string{"path": "app.conf"})}}},
				{Text: "Updated app.conf: port=3000 is now port=8080."},
			},
			Checks: []Check{
				{Type: "file_contains", Path: "app.conf", Text: "port=8080"},
				{Type: "file_not_contains", Path: "app.conf", Text: "port=3000"},
				{Type: "tool_called", Name: "edit_file"},
			},
			Skill:       "---\nname: config-port-change\ndescription: Change a port value in a simple key=value config file and verify it\nkeywords: port, config, change\nversion: 1\n---\n\n# Config port change\n\n## Steps\n1. Read the config file and find the current port line.\n2. Use edit_file with the full old line and the new line.\n3. Read the file again to verify the new port.\n",
			ReusePrompt: "Change the port value in service.cfg to 9090 and verify it.",
			ReuseSeed:   map[string]string{"service.cfg": "host=example.local\nport=80\n"},
			ReuseSteps: []provider.ScriptStep{
				{ToolCalls: []provider.ScriptCall{{Name: "read_file", Arguments: mustRaw(map[string]string{"path": "service.cfg"})}}},
				{ToolCalls: []provider.ScriptCall{{Name: "edit_file", Arguments: mustRaw(map[string]string{"path": "service.cfg", "old": "port=80", "new": "port=9090"})}}},
				{ToolCalls: []provider.ScriptCall{{Name: "read_file", Arguments: mustRaw(map[string]string{"path": "service.cfg"})}}},
				{Text: "Set port=9090 in service.cfg and verified it."},
			},
			ReuseChecks: []Check{
				{Type: "file_contains", Path: "service.cfg", Text: "port=9090"},
				{Type: "file_contains", Path: "service.cfg", Text: "host=example.local"},
			},
		},
		{
			ID: "find-info", Name: "Look up a fact in the workspace",
			Prompt: "Find the config file and tell me which port it uses. Do not change anything.",
			Seed:   map[string]string{"settings/config.txt": "service=api\nport=4321\n"},
			Steps: []provider.ScriptStep{
				{ToolCalls: []provider.ScriptCall{{Name: "list_dir", Arguments: mustRaw(map[string]string{"path": "."})}}},
				{ToolCalls: []provider.ScriptCall{{Name: "list_dir", Arguments: mustRaw(map[string]string{"path": "settings"})}}},
				{ToolCalls: []provider.ScriptCall{{Name: "read_file", Arguments: mustRaw(map[string]string{"path": "settings/config.txt"})}}},
				{Text: "The config file is settings/config.txt and it uses port 4321."},
			},
			Checks: []Check{
				{Type: "final_contains", Text: "4321"},
				{Type: "tool_called", Name: "list_dir"},
				{Type: "tool_called", Name: "read_file"},
				{Type: "no_skill_drafted"},
				{Type: "file_equals", Path: "settings/config.txt", Text: "service=api\nport=4321\n"},
			},
		},
		{
			ID: "changelog-entry", Name: "Add a changelog entry",
			Prompt: "Plan and write a changelog entry for version 1.2.0 of this project.",
			Seed:   map[string]string{"CHANGELOG.md": "# Changelog\n\n## 1.1.0\n- Initial release.\n"},
			Steps: []provider.ScriptStep{
				{ToolCalls: []provider.ScriptCall{{Name: "todo", Arguments: mustRaw(map[string]any{"todos": []map[string]string{
					{"content": "Read CHANGELOG.md", "status": "in_progress"},
					{"content": "Add the 1.2.0 entry", "status": "pending"},
				}})}}},
				{ToolCalls: []provider.ScriptCall{{Name: "read_file", Arguments: mustRaw(map[string]string{"path": "CHANGELOG.md"})}}},
				{ToolCalls: []provider.ScriptCall{{Name: "edit_file", Arguments: mustRaw(map[string]string{
					"path": "CHANGELOG.md", "old": "## 1.1.0", "new": "## 1.2.0\n- Added a status page.\n\n## 1.1.0",
				})}}},
				{Text: "Added the 1.2.0 entry to CHANGELOG.md above 1.1.0."},
			},
			Checks: []Check{
				{Type: "file_contains", Path: "CHANGELOG.md", Text: "## 1.2.0"},
				{Type: "file_contains", Path: "CHANGELOG.md", Text: "## 1.1.0"},
				{Type: "tool_called", Name: "edit_file"},
			},
			Skill:       "---\nname: changelog-entry\ndescription: Add a new version entry at the top of a Keep a Changelog style file\nkeywords: changelog, release, version, notes\nversion: 1\n---\n\n# Changelog entry\n\n## Steps\n1. Read the changelog and find the newest version heading.\n2. Insert the new version heading above it with short bullet points.\n3. Read the file again to check the order.\n",
			ReusePrompt: "Write a changelog entry for version 2.0.0 in HISTORY.md.",
			ReuseSeed:   map[string]string{"HISTORY.md": "# History\n\n## 1.0.0\n- First release.\n"},
			ReuseSteps: []provider.ScriptStep{
				{ToolCalls: []provider.ScriptCall{{Name: "read_file", Arguments: mustRaw(map[string]string{"path": "HISTORY.md"})}}},
				{ToolCalls: []provider.ScriptCall{{Name: "edit_file", Arguments: mustRaw(map[string]string{"path": "HISTORY.md", "old": "## 1.0.0", "new": "## 2.0.0\n- New dashboard.\n\n## 1.0.0"})}}},
				{ToolCalls: []provider.ScriptCall{{Name: "read_file", Arguments: mustRaw(map[string]string{"path": "HISTORY.md"})}}},
				{Text: "Added the 2.0.0 entry to HISTORY.md."},
			},
			ReuseChecks: []Check{
				{Type: "file_contains", Path: "HISTORY.md", Text: "## 2.0.0"},
				{Type: "file_contains", Path: "HISTORY.md", Text: "## 1.0.0"},
			},
		},
		{
			ID: "summarize-file", Name: "Read a file and summarize it",
			Prompt: "Read release-notes.txt and summarize it in one sentence.",
			Seed:   map[string]string{"release-notes.txt": "Version 2 adds a status page.\nVersion 2 adds cron jobs.\nVersion 2 fixes retries.\n"},
			Steps: []provider.ScriptStep{
				{ToolCalls: []provider.ScriptCall{{Name: "read_file", Arguments: mustRaw(map[string]string{"path": "release-notes.txt"})}}},
				{Text: "Version 2 adds a status page and cron jobs and fixes retries."},
			},
			Checks: []Check{
				{Type: "final_contains", Text: "status page"},
				{Type: "tool_called", Name: "read_file"},
				{Type: "no_skill_drafted"},
			},
			// A one-step lookup stays below the learning threshold.
			MinStepsForLearning: 2,
		},
	}
}

func mustRaw(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}

// Options controls the runner.
type Options struct {
	Scenarios []Scenario
	KeepWork  bool // keep temp directories (debugging)
}

// Run executes every scenario twice where a reuse prompt exists: once to
// solve the task and draft a skill, once to check that the skill is matched
// and reused on a similar task.
func Run(ctx context.Context, opts Options) (Report, error) {
	scenarios := opts.Scenarios
	if len(scenarios) == 0 {
		scenarios = Builtin()
	}
	rep := Report{Tasks: len(scenarios)}
	for _, sc := range scenarios {
		res := runScenario(ctx, sc)
		rep.Results = append(rep.Results, res)
		rep.TotalToolCalls += res.ToolCalls
		if res.Passed {
			rep.Passed++
		}
		if res.DraftedSkill != "" {
			rep.SkillsDrafted++
		}
		if res.ReuseRun {
			rep.ReuseCases++
			if res.SkillMatched && res.ReusePassed {
				rep.Reused++
			}
		}
	}
	if rep.Tasks > 0 {
		rep.PassRate = float64(rep.Passed) / float64(rep.Tasks) * 100
		rep.AvgToolCalls = float64(rep.TotalToolCalls) / float64(rep.Tasks)
	}
	if rep.ReuseCases > 0 {
		rep.ReuseRate = float64(rep.Reused) / float64(rep.ReuseCases) * 100
	}
	return rep, nil
}

func runScenario(ctx context.Context, sc Scenario) Result {
	res := Result{ID: sc.ID, Name: sc.Name}
	start := time.Now()
	defer func() { res.DurationMS = time.Since(start).Milliseconds() }()

	root, err := os.MkdirTemp("", "trellis-eval-*")
	if err != nil {
		res.Failures = append(res.Failures, "create temp dir: "+err.Error())
		return res
	}
	defer os.RemoveAll(root)
	ws := filepath.Join(root, "workspace")
	dataDir := filepath.Join(root, "home")
	for _, d := range []string{ws, dataDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			res.Failures = append(res.Failures, "mkdir: "+err.Error())
			return res
		}
	}
	for rel, content := range sc.Seed {
		p := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			res.Failures = append(res.Failures, "seed mkdir: "+err.Error())
			return res
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			res.Failures = append(res.Failures, "seed write: "+err.Error())
			return res
		}
	}

	open := func(p *provider.Mock, minSteps int) (*app.App, error) {
		cfg := config.Default()
		cfg.DataDir = dataDir
		cfg.Workspace = ws
		cfg.Provider = "mock"
		cfg.Approval = security.ApprovalConfig{Default: security.ActionAllow}
		cfg.Learning = config.LearningConfig{Enabled: true, MinSteps: minSteps, AutoAccept: true}
		cfg.Memory = config.MemoryConfig{Enabled: false, NudgeEvery: 1000}
		cfg.Cron.Missed = "skip"
		return app.OpenWithProvider(cfg, p)
	}

	minSteps := sc.MinStepsForLearning
	if minSteps <= 0 {
		toolCalls := 0
		for _, st := range sc.Steps {
			toolCalls += len(st.ToolCalls)
		}
		minSteps = toolCalls
		if minSteps < 1 {
			minSteps = 1
		}
	}
	script := &provider.Script{Scenarios: []provider.ScriptScenario{{
		Name: sc.Name, Match: sc.Prompt, Steps: sc.Steps, Final: sc.Final, Skill: sc.Skill,
	}}}
	p := provider.NewMock()
	p.SetScript(script)
	a, err := open(p, minSteps)
	if err != nil {
		res.Failures = append(res.Failures, "open app: "+err.Error())
		return res
	}
	defer a.Close()
	turn, runErr := a.Runner.RunTurn(ctx, "eval-"+sc.ID, sc.Prompt, agent.TurnOptions{Platform: "eval"})
	if runErr != nil {
		res.Failures = append(res.Failures, "run: "+runErr.Error())
	}
	final := ""
	if turn != nil {
		res.ToolCalls = turn.ToolCalls
		res.Steps = turn.Steps
		final = turn.FinalText
		res.Final = final
		if turn.DraftedSkill != nil {
			res.DraftedSkill = turn.DraftedSkill.Name
		}
	}
	toolNames := toolCallNames(a, "eval-"+sc.ID)
	if errs := checkAll(sc.Checks, ws, final, res.DraftedSkill, toolNames); len(errs) > 0 {
		res.Failures = append(res.Failures, errs...)
	}
	mainOK := len(res.Failures) == 0

	// Second run: a similar task should match and reuse the drafted skill.
	reuseOK := true
	if strings.TrimSpace(sc.ReusePrompt) != "" {
		res.ReuseRun = true
		for rel, content := range sc.ReuseSeed {
			p := filepath.Join(ws, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				res.Failures = append(res.Failures, "reuse seed mkdir: "+err.Error())
				reuseOK = false
				continue
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				res.Failures = append(res.Failures, "reuse seed write: "+err.Error())
				reuseOK = false
			}
		}
		reuseScript := &provider.Script{Scenarios: []provider.ScriptScenario{{
			Name: sc.Name + " (reuse)", Match: sc.ReusePrompt, Steps: sc.ReuseSteps, Final: sc.ReuseFinal,
		}}}
		rp := provider.NewMock()
		rp.SetScript(reuseScript)
		ra, oerr := open(rp, 99)
		if oerr != nil {
			res.Failures = append(res.Failures, "open reuse app: "+oerr.Error())
			reuseOK = false
		} else {
			rturn, rerr := ra.Runner.RunTurn(ctx, "eval-reuse-"+sc.ID, sc.ReusePrompt, agent.TurnOptions{Platform: "eval"})
			if rerr != nil {
				res.Failures = append(res.Failures, "reuse run: "+rerr.Error())
				reuseOK = false
			}
			if rturn != nil {
				res.ReuseToolCalls = rturn.ToolCalls
				wantSkill := sc.ReuseSkill
				if wantSkill == "" {
					wantSkill = res.DraftedSkill
				}
				for _, used := range rturn.SkillsUsed {
					if used == wantSkill && wantSkill != "" {
						res.SkillMatched = true
					}
				}
				if wantSkill == "" || !res.SkillMatched {
					res.Failures = append(res.Failures, fmt.Sprintf("reuse run did not match skill %q (used: %v)", wantSkill, rturn.SkillsUsed))
					reuseOK = false
				}
				rtools := toolCallNames(ra, "eval-reuse-"+sc.ID)
				if errs := checkAll(sc.ReuseChecks, ws, rturn.FinalText, res.DraftedSkill, rtools); len(errs) > 0 {
					res.Failures = append(res.Failures, prefixAll("reuse: ", errs)...)
					reuseOK = false
				}
			}
			_ = ra.Close()
		}
		res.ReusePassed = reuseOK
	}
	res.Passed = mainOK && reuseOK
	return res
}

func toolCallNames(a *app.App, sessionID string) []string {
	recs, err := a.Store.ListToolCalls(sessionID, 200)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.Name)
	}
	return out
}

func prefixAll(prefix string, errs []string) []string {
	out := make([]string, len(errs))
	for i, e := range errs {
		out[i] = prefix + e
	}
	return out
}

// checkAll evaluates checks and returns the failure messages.
func checkAll(checks []Check, ws, final, drafted string, toolNames []string) []string {
	var errs []string
	toolCount := map[string]int{}
	for _, n := range toolNames {
		toolCount[n]++
	}
	for _, c := range checks {
		switch c.Type {
		case "final_contains":
			if !strings.Contains(final, c.Text) {
				errs = append(errs, fmt.Sprintf("final answer does not contain %q", c.Text))
			}
		case "final_not_contains":
			if strings.Contains(final, c.Text) {
				errs = append(errs, fmt.Sprintf("final answer should not contain %q", c.Text))
			}
		case "file_exists":
			if _, err := os.Stat(filepath.Join(ws, filepath.FromSlash(c.Path))); err != nil {
				errs = append(errs, fmt.Sprintf("file %s is missing", c.Path))
			}
		case "file_not_exists":
			if _, err := os.Stat(filepath.Join(ws, filepath.FromSlash(c.Path))); err == nil {
				errs = append(errs, fmt.Sprintf("file %s should not exist", c.Path))
			}
		case "file_equals", "file_contains", "file_not_contains":
			raw, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(c.Path)))
			if err != nil {
				errs = append(errs, fmt.Sprintf("file %s: %v", c.Path, err))
				continue
			}
			switch c.Type {
			case "file_equals":
				if string(raw) != c.Text {
					errs = append(errs, fmt.Sprintf("file %s content mismatch: got %q", c.Path, string(raw)))
				}
			case "file_contains":
				if !strings.Contains(string(raw), c.Text) {
					errs = append(errs, fmt.Sprintf("file %s does not contain %q", c.Path, c.Text))
				}
			case "file_not_contains":
				if strings.Contains(string(raw), c.Text) {
					errs = append(errs, fmt.Sprintf("file %s should not contain %q", c.Path, c.Text))
				}
			}
		case "tool_called":
			if toolCount[c.Name] == 0 {
				errs = append(errs, fmt.Sprintf("tool %s was not called", c.Name))
			}
		case "tool_not_called":
			if toolCount[c.Name] > 0 {
				errs = append(errs, fmt.Sprintf("tool %s should not be called", c.Name))
			}
		case "max_tool_calls":
			if len(toolNames) > c.Num {
				errs = append(errs, fmt.Sprintf("expected at most %d tool calls, got %d", c.Num, len(toolNames)))
			}
		case "min_tool_calls":
			if len(toolNames) < c.Num {
				errs = append(errs, fmt.Sprintf("expected at least %d tool calls, got %d", c.Num, len(toolNames)))
			}
		case "skill_drafted":
			if drafted == "" {
				errs = append(errs, "expected a drafted skill")
			}
		case "no_skill_drafted":
			if drafted != "" {
				errs = append(errs, "expected no drafted skill, got "+drafted)
			}
		default:
			errs = append(errs, "unknown check type "+c.Type)
		}
	}
	return errs
}

// FormatReport renders the benchmark table as plain text.
func FormatReport(rep Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%-18s %-7s %-6s %-6s %-6s %-6s %s\n", "SCENARIO", "RESULT", "STEPS", "TOOLS", "SKILL", "REUSE", "NOTE")
	for _, r := range rep.Results {
		status := "pass"
		if !r.Passed {
			status = "FAIL"
		}
		skill := r.DraftedSkill
		if skill == "" {
			skill = "-"
		}
		reuse := "-"
		if r.ReuseRun {
			if r.SkillMatched && r.ReusePassed {
				reuse = fmt.Sprintf("yes (%d tools)", r.ReuseToolCalls)
			} else {
				reuse = "no"
			}
		}
		note := ""
		if len(r.Failures) > 0 {
			note = r.Failures[0]
		}
		fmt.Fprintf(&b, "%-18s %-7s %-6d %-6d %-6s %-6s %s\n", r.ID, status, r.Steps, r.ToolCalls, skill, reuse, note)
	}
	fmt.Fprintf(&b, "\nTasks: %d  Passed: %d (%.1f%%)  Avg tool calls/task: %.2f  Skills drafted: %d  Skill reuse: %d/%d (%.1f%%)\n",
		rep.Tasks, rep.Passed, rep.PassRate, rep.AvgToolCalls, rep.SkillsDrafted, rep.Reused, rep.ReuseCases, rep.ReuseRate)
	return b.String()
}

// ErrNoScenarios is returned when a scenario file has no scenarios.
var ErrNoScenarios = errors.New("evals: no scenarios")
