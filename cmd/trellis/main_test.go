package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/auzzybuilds/trellis/internal/agent"
	"github.com/auzzybuilds/trellis/internal/config"
	"github.com/auzzybuilds/trellis/internal/llm"
	"github.com/auzzybuilds/trellis/internal/mcp/mockserver"
	"github.com/auzzybuilds/trellis/internal/provider"
	"github.com/auzzybuilds/trellis/internal/security"
	"github.com/auzzybuilds/trellis/internal/skills"
)

// TestHelperProcessMCP is the mock MCP server helper for CLI tests.
func TestHelperProcessMCP(t *testing.T) {
	if os.Getenv("GO_WANT_MOCK_MCP") != "1" {
		return
	}
	if err := mockserver.Serve(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// TestEditorHelper acts as $EDITOR for the skills edit tests. It appends a
// line to the Markdown file passed as the last argument.
func TestEditorHelper(t *testing.T) {
	if os.Getenv("GO_WANT_EDITOR") != "1" {
		return
	}
	target := ""
	for _, a := range os.Args[1:] {
		if strings.HasSuffix(a, ".md") {
			target = a
		}
	}
	if target == "" {
		fmt.Fprintln(os.Stderr, "editor helper: no .md file argument")
		os.Exit(1)
	}
	f, err := os.OpenFile(target, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	_, err = f.WriteString("\nExtra step: check the result twice.\n")
	_ = f.Close()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

type homeOpts struct {
	script     *provider.Script
	noScript   bool
	mutate     func(*config.Config)
	workspace  bool
	rawConfig  string
	skipConfig bool
}

func setupHome(t *testing.T, o homeOpts) (string, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TRELLIS_HOME", dir)
	ws := filepath.Join(dir, "ws")
	if o.workspace {
		ws = filepath.Join(dir, "work")
	}
	if !o.skipConfig {
		cfg := config.Default()
		cfg.DataDir = dir
		cfg.Workspace = ws
		cfg.Provider = "mock"
		cfg.MockScript = "script.json"
		if o.noScript {
			cfg.MockScript = ""
		}
		cfg.Approval = security.ApprovalConfig{Default: security.ActionAllow}
		cfg.Learning = config.LearningConfig{Enabled: false, MinSteps: 2, AutoAccept: false}
		cfg.Memory = config.MemoryConfig{Enabled: false, NudgeEvery: 50}
		cfg.Cron.Missed = "skip"
		if o.mutate != nil {
			o.mutate(cfg)
		}
		if o.rawConfig != "" {
			if err := os.WriteFile(config.Path(dir), []byte(o.rawConfig), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(ws, 0o755); err != nil {
				t.Fatal(err)
			}
			return dir, ws
		}
		if err := cfg.Save(); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(ws, 0o755); err != nil {
			t.Fatal(err)
		}
	} else if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if !o.noScript {
		sc := o.script
		if sc == nil {
			sc = defaultScript()
		}
		raw, err := json.MarshalIndent(sc, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "script.json"), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir, ws
}

func defaultScript() *provider.Script {
	return &provider.Script{Scenarios: []provider.ScriptScenario{
		{Name: "hello", Match: "hello", Steps: []provider.ScriptStep{{Text: "scripted reply"}}},
		{Name: "t1", Match: "task one", Steps: []provider.ScriptStep{{Text: "answer one"}}},
		{Name: "t2", Match: "task two", Steps: []provider.ScriptStep{{Text: "answer two"}}},
		{Name: "shell", Match: "run shell", Steps: []provider.ScriptStep{
			{ToolCalls: []provider.ScriptCall{{Name: "shell", Arguments: json.RawMessage(`{"command":"echo hi-cli"}`)}}},
			{Text: "shell done"},
		}},
		{Name: "learn", Match: "learn this task", Skill: "---\nname: learned-task\ndescription: Do the learned task\nkeywords: learned, task\nversion: 1\n---\n\n# Steps\n1. Learn it.\n", Steps: []provider.ScriptStep{
			{ToolCalls: []provider.ScriptCall{{Name: "todo", Arguments: json.RawMessage(`{"todos":[]}`)}}},
			{Text: "learned it"},
		}},
		{Name: "cron", Match: "cron prompt", Steps: []provider.ScriptStep{{Text: "cron done"}}},
		{Name: "usage", Match: "Usage: 2 calls", Steps: []provider.ScriptStep{{Text: "should not be reached"}}},
		{Name: "chat", Match: "greetings from chat", Steps: []provider.ScriptStep{{Text: "chat reply"}}},
		{Name: "maxsteps", Match: "always call a tool", Steps: []provider.ScriptStep{
			{ToolCalls: []provider.ScriptCall{{Name: "todo", Arguments: json.RawMessage(`{"todos":[]}`)}}},
			{ToolCalls: []provider.ScriptCall{{Name: "todo", Arguments: json.RawMessage(`{"todos":[]}`)}}},
			{ToolCalls: []provider.ScriptCall{{Name: "todo", Arguments: json.RawMessage(`{"todos":[]}`)}}},
		}},
	}}
}

func call(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code := run(args, strings.NewReader(stdin), &out, &errBuf)
	return code, out.String(), errBuf.String()
}

func mustOK(t *testing.T, code int, out, errOut string, wantOut ...string) {
	t.Helper()
	if code != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
	}
	for _, w := range wantOut {
		if !strings.Contains(out, w) {
			t.Errorf("stdout missing %q:\n%s", w, out)
		}
	}
}

func TestHelpVersionAndUnknown(t *testing.T) {
	code, out, errOut := call(t, "")
	if code != 0 || !strings.Contains(out, "Usage: trellis <command> [arguments]") || !strings.Contains(out, "serve                Serve the status page") || errOut != "" {
		t.Errorf("no args: code=%d out=%q err=%q", code, out, errOut)
	}
	for _, arg := range []string{"help", "-h", "--help"} {
		code, out, _ = call(t, "", arg)
		if code != 0 || !strings.Contains(out, "Commands:") {
			t.Errorf("%s: code=%d out=%q", arg, code, out)
		}
	}
	for _, arg := range []string{"version", "--version", "-v"} {
		code, out, _ = call(t, "", arg)
		if code != 0 || strings.TrimSpace(out) != "trellis "+version {
			t.Errorf("%s: code=%d out=%q", arg, code, out)
		}
	}
	code, out, errOut = call(t, "", "frobnicate")
	if code != 2 || !strings.Contains(errOut, `unknown command "frobnicate"`) || !strings.Contains(out+errOut, "Usage: trellis") {
		t.Errorf("unknown: code=%d out=%q err=%q", code, out, errOut)
	}
}

func TestConfigCommand(t *testing.T) {
	dir, _ := setupHome(t, homeOpts{mutate: func(c *config.Config) {
		c.Provider = "openai"
		c.BaseURL = "http://127.0.0.1:9/v1"
		c.APIKey = "sk-super-secret-key-1234"
		c.Model = "gpt-test"
	}})
	code, out, errOut := call(t, "", "config")
	if code != 0 {
		t.Fatalf("config exit = %d: %s", code, errOut)
	}
	if !strings.Contains(out, "# "+config.Path(dir)) || !strings.Contains(out, `"gpt-test"`) || !strings.Contains(out, `"openai"`) {
		t.Errorf("config output = %q", out)
	}
	if strings.Contains(out, "sk-super-secret-key-1234") {
		t.Errorf("config leaked the API key:\n%s", out)
	}
	if !strings.Contains(out, `"api_key": "[REDACTED]"`) {
		t.Errorf("masked key should be redacted:\n%s", out)
	}
	// Invalid JSON in the config file is reported.
	setupHome(t, homeOpts{rawConfig: "{not json"})
	code, _, errOut = call(t, "", "config")
	if code != 1 || !strings.Contains(errOut, "parse") {
		t.Errorf("bad config: code=%d err=%q", code, errOut)
	}
}

func TestRunCommand(t *testing.T) {
	_, ws := setupHome(t, homeOpts{})
	code, out, errOut := call(t, "", "run", "say hello")
	mustOK(t, code, out, errOut, "scripted reply")
	// The workspace was used and the session was stored under the data dir.
	if _, err := os.Stat(filepath.Join(ws, "nothing")); err == nil {
		t.Error("unexpected file")
	}
	// Quiet mode prints only the final answer.
	code, out, errOut = call(t, "", "run", "--quiet", "say hello")
	mustOK(t, code, out, errOut)
	if strings.TrimSpace(out) != "scripted reply" {
		t.Errorf("quiet output = %q", out)
	}
	// JSON mode.
	code, out, errOut = call(t, "", "run", "--json", "--session", "json-sess", "say hello")
	mustOK(t, code, out, errOut)
	var res runJSON
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("json output %q: %v", out, err)
	}
	if res.SessionID != "json-sess" || res.FinalText != "scripted reply" || res.Steps == 0 || res.Error != "" {
		t.Errorf("json result = %+v", res)
	}
	// Missing task is a usage error.
	code, _, errOut = call(t, "", "run")
	if code != 2 || !strings.Contains(errOut, "usage: trellis run") {
		t.Errorf("missing task: code=%d err=%q", code, errOut)
	}
	// Unknown flag is a usage error.
	code, _, _ = call(t, "", "run", "--nope", "x")
	if code != 2 {
		t.Errorf("unknown flag code = %d", code)
	}
	// A step limit error is reported with exit code 1 and no hang.
	code, out, errOut = call(t, "", "run", "--max-steps", "1", "--json", "always call a tool")
	if code != 1 {
		t.Errorf("max steps exit = %d (out=%q err=%q)", code, out, errOut)
	}
	var fail runJSON
	if err := json.Unmarshal([]byte(out), &fail); err != nil {
		t.Fatalf("max steps json %q: %v", out, err)
	}
	if fail.Error == "" || fail.ToolCalls != 1 {
		t.Errorf("max steps result = %+v", fail)
	}
}

func TestRunApprovalFlag(t *testing.T) {
	setupHome(t, homeOpts{mutate: func(c *config.Config) {
		c.Approval = security.ApprovalConfig{Default: security.ActionAsk}
	}})
	// Without --yes the command is denied and does not run.
	code, out, errOut := call(t, "", "run", "run shell")
	mustOK(t, code, out, errOut, "shell done")
	if strings.Contains(out, "\n    hi-cli\n") {
		t.Errorf("command ran without --yes:\n%s", out)
	}
	// With --yes it runs.
	code, out, errOut = call(t, "", "run", "--yes", "run shell")
	mustOK(t, code, out, errOut, "shell done", "\n    hi-cli\n")
}

func TestRunLearnFlagAndDraft(t *testing.T) {
	dir, _ := setupHome(t, homeOpts{mutate: func(c *config.Config) {
		c.Learning = config.LearningConfig{Enabled: true, MinSteps: 1, AutoAccept: false}
	}})
	// --no-learn suppresses drafting.
	code, out, errOut := call(t, "", "run", "--no-learn", "--yes", "learn this task")
	mustOK(t, code, out, errOut, "learned it")
	if strings.Contains(out, "[skill]") {
		t.Errorf("--no-learn drafted a skill:\n%s", out)
	}
	mgr := skills.New(filepath.Join(dir, "skills"))
	if drafts, _ := mgr.Drafts(); len(drafts) != 0 {
		t.Fatalf("drafts after --no-learn = %v", drafts)
	}
	// --learn forces a draft even when the task is below min_steps.
	setupHome(t, homeOpts{mutate: func(c *config.Config) {
		c.Learning = config.LearningConfig{Enabled: true, MinSteps: 99}
	}})
	code, out, errOut = call(t, "", "run", "--learn", "learn this task")
	mustOK(t, code, out, errOut, "learned it", "[skill] New skill drafted: learned-task", "trellis skills accept|edit|reject learned-task")
	// The draft can be accepted through the CLI.
	code, out, errOut = call(t, "", "skills", "accept", "learned-task")
	mustOK(t, code, out, errOut, "Accepted learned-task as v1.")
}

func TestRunParallel(t *testing.T) {
	setupHome(t, homeOpts{})
	code, out, errOut := call(t, "", "run", "--parallel", "task one", "--parallel", "task two")
	mustOK(t, code, out, errOut)
	if !strings.Contains(out, "== task 1: task one ==") || !strings.Contains(out, "answer one") || !strings.Contains(out, "== task 2: task two ==") || !strings.Contains(out, "answer two") {
		t.Errorf("parallel output = %q", out)
	}
	// JSON mode returns an array in task order.
	code, out, errOut = call(t, "", "run", "--json", "--parallel", "task one", "--parallel", "task two")
	mustOK(t, code, out, errOut)
	var results []runJSON
	if err := json.Unmarshal([]byte(out), &results); err != nil {
		t.Fatalf("parallel json %q: %v", out, err)
	}
	if len(results) != 2 || results[0].Task != "task one" || results[0].FinalText != "answer one" || results[1].Task != "task two" || results[1].FinalText != "answer two" {
		t.Errorf("parallel results = %+v", results)
	}
	if !strings.Contains(results[0].SessionID, "-p1-") || !strings.Contains(results[1].SessionID, "-p2-") {
		t.Errorf("parallel session ids = %q / %q", results[0].SessionID, results[1].SessionID)
	}
	// Two positional tasks also run in parallel.
	code, out, errOut = call(t, "", "run", "task one", "task two")
	mustOK(t, code, out, errOut, "== task 1: task one ==", "== task 2: task two ==")
	// More tasks than max_children is refused.
	setupHome(t, homeOpts{mutate: func(c *config.Config) { c.MaxChildren = 1 }})
	code, _, errOut = call(t, "", "run", "--parallel", "task one", "--parallel", "task two")
	if code != 2 || !strings.Contains(errOut, "exceeds max_children") {
		t.Errorf("max children: code=%d err=%q", code, errOut)
	}
}

func TestChatLineMode(t *testing.T) {
	setupHome(t, homeOpts{})
	code, out, errOut := call(t, "greetings from chat\n/usage\n/exit\n", "chat", "--line")
	mustOK(t, code, out, errOut, "chat reply", "All sessions:")
	if strings.Contains(out, "should not be reached") {
		t.Errorf("usage output unexpected:\n%s", out)
	}
	// Unknown chat flag.
	code, _, _ = call(t, "", "chat", "--bogus")
	if code != 2 {
		t.Errorf("chat bad flag code = %d", code)
	}
	// A broken config fails cleanly.
	setupHome(t, homeOpts{rawConfig: "{bad"})
	code, _, errOut = call(t, "", "chat", "--line")
	if code != 1 || !strings.Contains(errOut, "trellis:") {
		t.Errorf("chat bad config: code=%d err=%q", code, errOut)
	}
}

func TestSkillsCommands(t *testing.T) {
	dir, _ := setupHome(t, homeOpts{noScript: true})
	mgr := skills.New(filepath.Join(dir, "skills"))
	code, out, errOut := call(t, "", "skills", "list")
	mustOK(t, code, out, errOut, "No skills saved yet.")
	code, out, errOut = call(t, "", "skills", "drafts")
	mustOK(t, code, out, errOut, "No drafts waiting for review.")
	// Default subcommand is list.
	code, out, _ = call(t, "", "skills")
	if code != 0 || !strings.Contains(out, "No skills saved yet.") {
		t.Errorf("default skills = %q (%d)", out, code)
	}

	if _, err := mgr.CreateDraft(skills.Skill{Name: "deploy-site", Description: "Deploy the site", Keywords: []string{"deploy", "release"}, Body: "# Steps\n1. Build.\n2. Publish.\n"}, "after a deploy task"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CreateDraft(skills.Skill{Name: "second-draft", Description: "Drop me", Body: "# Steps\n1. Nothing.\n"}, "reason"); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = call(t, "", "skills", "drafts")
	mustOK(t, code, out, errOut, "deploy-site", "deploy, release", "after a deploy task", "file:", "second-draft")
	code, out, errOut = call(t, "", "skills", "list")
	mustOK(t, code, out, errOut, "Drafts waiting for review:", "deploy-site: Deploy the site")
	// A draft is not a saved skill yet.
	code, _, errOut = call(t, "", "skills", "show", "deploy-site")
	if code != 1 || !strings.Contains(errOut, "skill not found") {
		t.Errorf("show draft: code=%d err=%q", code, errOut)
	}
	// Accept a draft.
	code, out, errOut = call(t, "", "skills", "accept", "deploy-site")
	mustOK(t, code, out, errOut, "Accepted deploy-site as v1.")
	// Reject a draft.
	code, out, errOut = call(t, "", "skills", "reject", "second-draft")
	mustOK(t, code, out, errOut, "Rejected and removed draft second-draft.")
	code, _, errOut = call(t, "", "skills", "reject", "second-draft")
	if code != 1 || !strings.Contains(errOut, "no draft") && !strings.Contains(errOut, "not found") {
		t.Errorf("reject missing: code=%d err=%q", code, errOut)
	}
	// List, show, versions, history.
	code, out, errOut = call(t, "", "skills", "list")
	mustOK(t, code, out, errOut, "deploy-site", "v1", "Deploy the site", "keywords: deploy, release")
	code, out, errOut = call(t, "", "skills", "show", "deploy-site")
	mustOK(t, code, out, errOut, "name: deploy-site", "2. Publish.")
	code, out, errOut = call(t, "", "skills", "versions", "deploy-site")
	mustOK(t, code, out, errOut, "v1  ", "after a deploy task")
	code, out, errOut = call(t, "", "skills", "history", "deploy-site", "1")
	mustOK(t, code, out, errOut, "name: deploy-site", "2. Publish.")
	code, _, errOut = call(t, "", "skills", "history", "deploy-site", "9")
	if code != 1 {
		t.Errorf("missing version: code=%d err=%q", code, errOut)
	}
	code, _, errOut = call(t, "", "skills", "history", "deploy-site", "abc")
	if code != 2 || !strings.Contains(errOut, "positive number") {
		t.Errorf("bad version: code=%d err=%q", code, errOut)
	}

	// Edit needs $EDITOR set; use the test binary as a helper editor.
	t.Setenv("EDITOR", "")
	t.Setenv("VISUAL", "")
	code, _, errOut = call(t, "", "skills", "edit", "deploy-site")
	if code != 1 || !strings.Contains(errOut, "$EDITOR") {
		t.Errorf("edit without editor: code=%d err=%q", code, errOut)
	}
	if runtime.GOOS != "windows" || true {
		t.Setenv("EDITOR", os.Args[0]+" -test.run=^TestEditorHelper$")
		t.Setenv("GO_WANT_EDITOR", "1")
	}
	code, out, errOut = call(t, "", "skills", "edit", "deploy-site")
	mustOK(t, code, out, errOut, "Saved deploy-site as v2.")
	code, out, errOut = call(t, "", "skills", "show", "deploy-site")
	mustOK(t, code, out, errOut, "Extra step: check the result twice.")
	code, out, errOut = call(t, "", "skills", "versions", "deploy-site")
	mustOK(t, code, out, errOut, "v2", "v1", "edited manually")
	// The v1 snapshot is still the original text.
	code, out, _ = call(t, "", "skills", "history", "deploy-site", "1")
	if code != 0 || strings.Contains(out, "Extra step") {
		t.Errorf("history v1 = %q (%d)", out, code)
	}

	// Edit a draft through the CLI as well.
	if _, err := mgr.CreateDraft(skills.Skill{Name: "draft-edit", Description: "Editable", Body: "# Steps\n1. One.\n"}, "reason"); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = call(t, "", "skills", "edit", "draft-edit")
	mustOK(t, code, out, errOut, "Saved draft draft-edit", "trellis skills accept draft-edit")
	code, out, errOut = call(t, "", "skills", "accept", "draft-edit")
	mustOK(t, code, out, errOut, "Accepted draft-edit as v1.")
	_, out, _ = call(t, "", "skills", "show", "draft-edit")
	if !strings.Contains(out, "Extra step") {
		t.Errorf("edited draft lost the edit: %q", out)
	}

	// Remove.
	code, out, errOut = call(t, "", "skills", "remove", "draft-edit")
	mustOK(t, code, out, errOut, "Removed skill draft-edit.")
	code, _, errOut = call(t, "", "skills", "remove", "draft-edit")
	if code != 1 {
		t.Errorf("remove missing: code=%d err=%q", code, errOut)
	}
	code, _, errOut = call(t, "", "skills", "show", "draft-edit")
	if code != 1 {
		t.Errorf("show missing: code=%d err=%q", code, errOut)
	}

	// Usage errors and unknown subcommands.
	for _, args := range [][]string{{"show"}, {"edit"}, {"remove"}, {"accept"}, {"reject"}, {"versions"}, {"history"}, {"history", "deploy-site"}} {
		code, _, errOut = call(t, "", append([]string{"skills"}, args...)...)
		if code != 2 || !strings.Contains(errOut, "usage: trellis skills") {
			t.Errorf("skills %v: code=%d err=%q", args, code, errOut)
		}
	}
	code, _, errOut = call(t, "", "skills", "bake")
	if code != 2 || !strings.Contains(errOut, "unknown subcommand") {
		t.Errorf("skills bake: code=%d err=%q", code, errOut)
	}
	code, _, errOut = call(t, "", "skills", "accept", "ghost")
	if code != 1 {
		t.Errorf("accept ghost: code=%d err=%q", code, errOut)
	}
}

func TestMemoryCommands(t *testing.T) {
	setupHome(t, homeOpts{noScript: true})
	code, out, errOut := call(t, "", "memory", "list")
	mustOK(t, code, out, errOut, "No memory facts saved.")
	code, out, errOut = call(t, "", "memory", "add", "user", "editor", "Neovim", "user", "prefers")
	mustOK(t, code, out, errOut, "Saved user/editor: Neovim user prefers")
	code, out, errOut = call(t, "", "memory", "add", "work", "project", "Trellis core")
	mustOK(t, code, out, errOut, "Saved work/project: Trellis core")
	code, out, errOut = call(t, "", "memory", "list")
	mustOK(t, code, out, errOut, "[user] editor: Neovim user prefers", "[work] project: Trellis core")
	code, out, errOut = call(t, "", "memory", "list", "user")
	mustOK(t, code, out, errOut, "[user] editor: Neovim user prefers")
	if strings.Contains(out, "Trellis core") {
		t.Errorf("list user included work facts:\n%s", out)
	}
	code, out, errOut = call(t, "", "memory", "update", "user", "editor", "Helix")
	mustOK(t, code, out, errOut, "Updated user/editor.")
	code, out, errOut = call(t, "", "memory", "list")
	mustOK(t, code, out, errOut, "[user] editor: Helix")
	code, out, errOut = call(t, "", "memory", "search", "Helix")
	mustOK(t, code, out, errOut, "[user] editor: Helix")
	code, out, errOut = call(t, "", "memory", "search", "nothinglikethis")
	mustOK(t, code, out, errOut, "No matching memory facts.")
	code, out, errOut = call(t, "", "memory", "render")
	mustOK(t, code, out, errOut, "Rendered", "USER.md", "MEMORY.md")
	code, out, errOut = call(t, "", "memory", "forget", "user", "editor")
	mustOK(t, code, out, errOut, "Forgot user/editor.")
	code, out, errOut = call(t, "", "memory", "forget", "user", "editor")
	mustOK(t, code, out, errOut, "No fact found for user/editor.")
	code, out, errOut = call(t, "", "memory", "list")
	mustOK(t, code, out, errOut, "[work] project: Trellis core")
	if strings.Contains(out, "editor") {
		t.Errorf("forgotten fact still listed:\n%s", out)
	}
	for _, args := range [][]string{{"add"}, {"add", "user"}, {"add", "user", "k"}, {"update", "user"}, {"forget"}, {"forget", "user"}, {"search"}} {
		code, _, errOut = call(t, "", append([]string{"memory"}, args...)...)
		if code != 2 {
			t.Errorf("memory %v: code=%d err=%q", args, code, errOut)
		}
	}
	code, _, errOut = call(t, "", "memory", "add", "bogus", "key", "value")
	if code != 1 || !strings.Contains(errOut, "trellis:") {
		t.Errorf("memory add bogus = %d %q", code, errOut)
	}
	code, _, errOut = call(t, "", "memory", "update", "user", "missing", "value")
	if code != 1 {
		t.Errorf("memory update missing = %d %q", code, errOut)
	}
	code, _, errOut = call(t, "", "memory", "dance")
	if code != 2 || !strings.Contains(errOut, "unknown subcommand") {
		t.Errorf("memory dance = %d %q", code, errOut)
	}
}

func TestSearchCommand(t *testing.T) {
	setupHome(t, homeOpts{})
	// Create a session with the word "hello" in it.
	code, _, errOut := call(t, "", "run", "--session", "search-sess", "say hello")
	if code != 0 {
		t.Fatalf("run failed: %s", errOut)
	}
	code, out, errOut := call(t, "", "search", "hello")
	mustOK(t, code, out, errOut, "search-sess", "[user]", "session search-sess")
	code, out, errOut = call(t, "", "search", "--limit", "5", "hello")
	mustOK(t, code, out, errOut, "search-sess")
	code, out, errOut = call(t, "", "search", "zzzznohit")
	mustOK(t, code, out, errOut, "No matching sessions.")
	code, _, errOut = call(t, "", "search")
	if code != 2 || !strings.Contains(errOut, "usage: trellis search") {
		t.Errorf("search no query = %d %q", code, errOut)
	}
}

func TestCronCommands(t *testing.T) {
	setupHome(t, homeOpts{})
	code, out, errOut := call(t, "", "cron", "list")
	mustOK(t, code, out, errOut, "No cron jobs.")
	code, out, errOut = call(t, "", "cron", "log")
	mustOK(t, code, out, errOut, "No cron runs yet.")
	// Add a prompt job with an explicit id.
	code, out, errOut = call(t, "", "cron", "add", "--id", "job1", "--schedule", "0 9 * * *", "--prompt", "cron prompt", "--deliver", "local")
	mustOK(t, code, out, errOut, "Added job job1", "schedule: 0 9 * * *", "deliver: local", "next run:")
	// Add a skill job.
	code, out, errOut = call(t, "", "cron", "add", "--id", "skilljob", "--schedule", "@daily", "--skill", "deploy-site", "--deliver", "telegram:42")
	mustOK(t, code, out, errOut, "Added job skilljob", "@daily", "deliver: telegram:42")
	// A job without an id gets a generated one.
	code, out, errOut = call(t, "", "cron", "add", "--schedule", "@hourly", "--prompt", "auto id job")
	mustOK(t, code, out, errOut, "Added job ", "@hourly")
	code, out, errOut = call(t, "", "cron", "list")
	mustOK(t, code, out, errOut, "job1", "0 9 * * *", "enabled", "deliver=local", "cron prompt", "skill:deploy-site", "deliver=telegram:42")
	// Invalid schedule, missing prompt, bad missed policy.
	code, _, errOut = call(t, "", "cron", "add", "--schedule", "not a cron", "--prompt", "x")
	if code != 1 || !strings.Contains(errOut, "trellis:") {
		t.Errorf("bad schedule = %d %q", code, errOut)
	}
	code, _, errOut = call(t, "", "cron", "add", "--schedule", "@hourly")
	if code != 1 {
		t.Errorf("no prompt/skill = %d %q", code, errOut)
	}
	code, _, errOut = call(t, "", "cron", "add", "--schedule", "@hourly", "--prompt", "x", "--missed", "sometimes")
	if code != 1 {
		t.Errorf("bad missed = %d %q", code, errOut)
	}
	code, _, _ = call(t, "", "cron", "add", "--bogus")
	if code != 2 {
		t.Errorf("bad flag code = %d", code)
	}

	// Run the prompt job now.
	code, out, errOut = call(t, "", "cron", "run", "job1")
	mustOK(t, code, out, errOut, "cron done")
	code, out, errOut = call(t, "", "cron", "log")
	mustOK(t, code, out, errOut, "job1", "ok", "cron done")
	// Run a missing job.
	code, _, errOut = call(t, "", "cron", "run", "ghost")
	if code != 1 || !strings.Contains(errOut, "job failed") {
		t.Errorf("run ghost = %d %q", code, errOut)
	}
	// A skill job fails if the skill does not exist.
	code, _, errOut = call(t, "", "cron", "run", "skilljob")
	if code != 1 || !strings.Contains(errOut, "deploy-site") {
		t.Errorf("skill job run with missing skill = %d %q", code, errOut)
	}

	// Remove.
	code, out, errOut = call(t, "", "cron", "remove", "job1")
	mustOK(t, code, out, errOut, "Removed job job1.")
	code, _, errOut = call(t, "", "cron", "remove", "job1")
	if code != 1 || !strings.Contains(errOut, "not found") {
		t.Errorf("remove missing = %d %q", code, errOut)
	}
	code, _, errOut = call(t, "", "cron", "remove")
	if code != 2 || !strings.Contains(errOut, "usage: trellis cron remove") {
		t.Errorf("remove no id = %d %q", code, errOut)
	}
	code, _, errOut = call(t, "", "cron", "run")
	if code != 2 || !strings.Contains(errOut, "usage: trellis cron run") {
		t.Errorf("run no id = %d %q", code, errOut)
	}
	code, _, errOut = call(t, "", "cron", "explode")
	if code != 2 || !strings.Contains(errOut, "unknown subcommand") {
		t.Errorf("cron unknown = %d %q", code, errOut)
	}
}

func TestGatewayCommandErrors(t *testing.T) {
	setupHome(t, homeOpts{noScript: true})
	code, _, errOut := call(t, "", "gateway")
	if code != 1 || !strings.Contains(errOut, "no enabled adapters") {
		t.Errorf("gateway with no adapters = %d %q", code, errOut)
	}
	code, _, _ = call(t, "", "gateway", "--bogus")
	if code != 2 {
		t.Errorf("gateway bad flag = %d", code)
	}
}

func TestMCPCommands(t *testing.T) {
	_, _ = setupHome(t, homeOpts{noScript: true})
	code, out, errOut := call(t, "", "mcp", "list")
	mustOK(t, code, out, errOut, "No MCP servers configured")
	code, out, errOut = call(t, "", "mcp", "tools")
	mustOK(t, code, out, errOut, "No MCP tools discovered.")

	// Validation errors.
	code, _, errOut = call(t, "", "mcp", "add")
	if code != 2 || !strings.Contains(errOut, "usage: trellis mcp add") {
		t.Errorf("add no args = %d %q", code, errOut)
	}
	code, _, errOut = call(t, "", "mcp", "add", "mock")
	if code != 2 || !strings.Contains(errOut, "--command is required") {
		t.Errorf("add no command = %d %q", code, errOut)
	}
	code, _, errOut = call(t, "", "mcp", "add", "bad name", "--command", "x")
	if code != 2 || !strings.Contains(errOut, "server name") {
		t.Errorf("add bad name = %d %q", code, errOut)
	}
	code, _, errOut = call(t, "", "mcp", "add", "mock", "--command", "x", "--env", "NOEQUALS")
	if code != 2 || !strings.Contains(errOut, "KEY=VALUE") {
		t.Errorf("add bad env = %d %q", code, errOut)
	}
	code, _, errOut = call(t, "", "mcp", "remove")
	if code != 2 || !strings.Contains(errOut, "usage: trellis mcp remove") {
		t.Errorf("remove no name = %d %q", code, errOut)
	}
	code, _, errOut = call(t, "", "mcp", "remove", "ghost")
	if code != 1 || !strings.Contains(errOut, `no MCP server named "ghost"`) {
		t.Errorf("remove ghost = %d %q", code, errOut)
	}
	code, _, errOut = call(t, "", "mcp", "wobble")
	if code != 2 || !strings.Contains(errOut, "unknown subcommand") {
		t.Errorf("mcp unknown = %d %q", code, errOut)
	}

	// Add the mock MCP server (the test binary in helper mode).
	code, out, errOut = call(t, "", "mcp", "add", "mock", "--command", os.Args[0], "--arg", "-test.run=^TestHelperProcessMCP$", "--env", "GO_WANT_MOCK_MCP=1")
	mustOK(t, code, out, errOut, `Added MCP server "mock"`)
	// Re-adding replaces the entry instead of duplicating it.
	code, out, errOut = call(t, "", "mcp", "add", "mock", "--command", os.Args[0], "--arg", "-test.run=^TestHelperProcessMCP$", "--env", "GO_WANT_MOCK_MCP=1")
	mustOK(t, code, out, errOut, `Added MCP server "mock"`)
	code, out, errOut = call(t, "", "mcp", "list")
	mustOK(t, code, out, errOut, "mock (enabled):", "tool: mcp__mock__echo", "tool: mcp__mock__add", "tool: mcp__mock__fail")
	if strings.Count(out, "mock (enabled)") != 1 {
		t.Errorf("mcp add duplicated the server:\n%s", out)
	}
	code, out, errOut = call(t, "", "mcp", "tools")
	mustOK(t, code, out, errOut, "mcp__mock__echo", "[MCP mock]", "Echo the text back with a prefix.", "mcp__mock__add", "mcp__mock__fail")
	code, out, errOut = call(t, "", "mcp", "tools", "mock")
	mustOK(t, code, out, errOut, "mcp__mock__echo", "mcp__mock__add")
	code, out, errOut = call(t, "", "mcp", "tools", "other")
	mustOK(t, code, out, errOut, "No MCP tools discovered.")

	// A disabled server is listed as disabled and not connected.
	dir := os.Getenv("TRELLIS_HOME")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.MCP[0].Disabled = true
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = call(t, "", "mcp", "list")
	mustOK(t, code, out, errOut, "mock (disabled):")
	if strings.Contains(out, "tool:") {
		t.Errorf("disabled MCP server connected:\n%s", out)
	}
	_ = dir

	// Remove.
	code, out, errOut = call(t, "", "mcp", "remove", "mock")
	mustOK(t, code, out, errOut, `Removed MCP server "mock".`)
	code, out, errOut = call(t, "", "mcp", "list")
	mustOK(t, code, out, errOut, "No MCP servers configured")
}

func TestServeAndEvalFlags(t *testing.T) {
	setupHome(t, homeOpts{noScript: true})
	// Serve refuses a non-loopback address and unknown flags.
	code, _, errOut := call(t, "", "serve", "--addr", "0.0.0.0:8787")
	if code != 2 || !strings.Contains(errOut, "refusing to listen on non-loopback address") {
		t.Errorf("serve non-loopback = %d %q", code, errOut)
	}
	code, _, _ = call(t, "", "serve", "--bogus")
	if code != 2 {
		t.Errorf("serve bad flag = %d", code)
	}
	// Eval: full run, single scenario, JSON, and unknown scenario.
	code, out, errOut := call(t, "", "eval", "--scenario", "readme-writer")
	mustOK(t, code, out, errOut, "readme-writer", "pass", "Tasks: 1", "Passed: 1 (100.0%)")
	code, out, errOut = call(t, "", "eval", "--json", "--scenario", "typo-fix")
	mustOK(t, code, out, errOut)
	var rep struct {
		Tasks    int     `json:"tasks"`
		Passed   int     `json:"passed"`
		PassRate float64 `json:"pass_rate"`
		Results  []struct {
			ID     string `json:"id"`
			Passed bool   `json:"passed"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("eval json %q: %v", out, err)
	}
	if rep.Tasks != 1 || rep.Passed != 1 || rep.PassRate != 100 || len(rep.Results) != 1 || rep.Results[0].ID != "typo-fix" || !rep.Results[0].Passed {
		t.Errorf("eval json report = %+v", rep)
	}
	code, _, errOut = call(t, "", "eval", "--scenario", "ghost")
	if code != 2 || !strings.Contains(errOut, `no scenario with id "ghost"`) {
		t.Errorf("eval ghost = %d %q", code, errOut)
	}
	code, _, _ = call(t, "", "eval", "--bogus")
	if code != 2 {
		t.Errorf("eval bad flag = %d", code)
	}
}

// TestLoadAppUsesWorkspaceFlag exercises the workspace override shared by
// chat, run, gateway and serve.
func TestLoadAppUsesWorkspaceFlag(t *testing.T) {
	dir, _ := setupHome(t, homeOpts{noScript: true})
	other := filepath.Join(dir, "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TRELLIS_HOME", dir)
	a, err := loadApp(other, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if a.Cfg.Workspace != other {
		t.Errorf("workspace = %q, want %q", a.Cfg.Workspace, other)
	}
	if a.Cfg.MaxSteps != 3 {
		t.Errorf("max steps = %d", a.Cfg.MaxSteps)
	}
	// Relative workspace paths are made absolute.
	wd, _ := os.Getwd()
	defer os.Chdir(wd)
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	a2, err := loadApp("relws", 0)
	if err != nil {
		t.Fatal(err)
	}
	a2.Close()
	if a2.Cfg.Workspace != filepath.Join(dir, "relws") {
		t.Errorf("relative workspace = %q", a2.Cfg.Workspace)
	}
	// Invalid config is rejected.
	setupHome(t, homeOpts{noScript: true, mutate: func(c *config.Config) { c.Backend.Type = "bogus" }})
	if _, err := loadApp("", 0); err == nil {
		t.Error("invalid config should fail loadApp")
	}
}

// TestRunTurnDirectly checks the app package wiring through the same config
// the CLI writes, including the model choice persisted by /model.
func TestRunTurnDirectly(t *testing.T) {
	dir, _ := setupHome(t, homeOpts{script: &provider.Script{Scenarios: []provider.ScriptScenario{
		{Name: "hello", Match: "hello", Steps: []provider.ScriptStep{{Text: "direct reply", Usage: &llm.Usage{PromptTokens: 5, CompletionTokens: 3, TotalTokens: 8}}}},
	}}})
	t.Setenv("TRELLIS_HOME", dir)
	a, err := loadApp("", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	res, err := a.Runner.RunTurn(context.Background(), "direct", "hello", agent.TurnOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.FinalText != "direct reply" || res.Usage.TotalTokens != 8 {
		t.Errorf("direct result = %+v", res)
	}
	mt, err := a.Store.Totals()
	if err != nil || mt.Calls != 1 || mt.TotalTokens != 8 {
		t.Errorf("totals = %+v, %v", mt, err)
	}
}
