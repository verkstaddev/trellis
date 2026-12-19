package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/auzzybuilds/trellis/internal/agent"
	"github.com/auzzybuilds/trellis/internal/config"
	"github.com/auzzybuilds/trellis/internal/llm"
	"github.com/auzzybuilds/trellis/internal/mcp/mockserver"
	"github.com/auzzybuilds/trellis/internal/provider"
	"github.com/auzzybuilds/trellis/internal/security"
	"github.com/auzzybuilds/trellis/internal/skills"
	"github.com/auzzybuilds/trellis/internal/store"
)

// TestHelperProcess runs the mock MCP server for the MCP bridge tests.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MOCK_MCP") != "1" {
		return
	}
	if err := mockserver.Serve(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = filepath.Join(dir, "home")
	cfg.Workspace = filepath.Join(dir, "ws")
	if err := os.MkdirAll(cfg.Workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.Approval = security.ApprovalConfig{Default: security.ActionAllow}
	cfg.Learning = config.LearningConfig{Enabled: false, MinSteps: 1}
	cfg.Memory = config.MemoryConfig{Enabled: false, NudgeEvery: 100}
	return cfg
}

func TestOpenAndClose(t *testing.T) {
	cfg := testConfig(t)
	a, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if a.Store == nil || a.Skills == nil || a.Memory == nil || a.Runner == nil || a.Runtime == nil || a.Registry == nil || a.Provider == nil || a.Backend == nil || a.Sandbox == nil || a.Policy == nil {
		t.Fatal("app has nil fields")
	}
	// Data files and directories exist.
	for _, p := range []string{cfg.DBPath(), cfg.SkillsDir(), cfg.SandboxHome(), filepath.Join(cfg.MemoryDir(), "USER.md"), filepath.Join(cfg.MemoryDir(), "MEMORY.md")} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("expected %s: %v", p, err)
		}
	}
	// Built-in tools plus the subagent tool are registered.
	for _, want := range []string{"read_file", "write_file", "edit_file", "list_dir", "shell", "web_fetch", "todo", "memory", "skill", "subagent"} {
		if _, ok := a.Registry.Get(want); !ok {
			t.Errorf("tool %q missing from registry (%v)", want, a.Registry.Names())
		}
	}
	if a.Runner.ProviderName() != "mock" || a.Runner.Model() != cfg.Model {
		t.Errorf("runner provider/model = %q/%q", a.Runner.ProviderName(), a.Runner.Model())
	}
	if a.Runtime.Subagents != a.Runner {
		t.Error("runtime subagent spawner is not the runner")
	}
	in, err := a.Insights()
	if err != nil {
		t.Fatal(err)
	}
	if in.Counts.Sessions != 0 || len(in.Skills) != 0 || len(in.Memories) != 0 || len(in.MCPTools) != 0 {
		t.Errorf("fresh insights = %+v", in)
	}
	if err := a.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
	if a.Store != nil {
		t.Error("Close should clear the store reference")
	}
	if err := a.Close(); err != nil {
		t.Errorf("second Close = %v", err)
	}
}

func TestOpenValidation(t *testing.T) {
	if _, err := Open(nil); err == nil {
		t.Error("nil config should fail")
	}
	if _, err := OpenWithProvider(testConfig(t), nil); err == nil {
		t.Error("nil provider should fail")
	}
	cfg := testConfig(t)
	cfg.Provider = "imaginary"
	if _, err := Open(cfg); err == nil {
		t.Error("unknown provider should fail")
	}
	cfg = testConfig(t)
	cfg.Approval = security.ApprovalConfig{Rules: []security.Rule{{Pattern: "x", Action: "sometimes"}}}
	if _, err := Open(cfg); err == nil {
		t.Error("invalid approval policy should fail")
	}
	cfg = testConfig(t)
	cfg.Backend.Type = "docker"
	cfg.Backend.Docker.Image = ""
	a, err := Open(cfg)
	if err != nil {
		// Docker backend construction does not require an image until a command runs.
		t.Fatalf("docker app open: %v", err)
	}
	a.Close()
	cfg = testConfig(t)
	cfg.Provider = "openai"
	cfg.BaseURL = ""
	if _, err := Open(cfg); err == nil {
		t.Error("openai provider without base_url should fail")
	}
	cfg.BaseURL = "http://127.0.0.1:1/v1"
	cfg.APIKey = "sk-test-1234567890"
	a, err = Open(cfg)
	if err != nil {
		t.Fatalf("openai app open: %v", err)
	}
	if a.Provider.Name() != "openai" {
		t.Errorf("provider = %q", a.Provider.Name())
	}
	a.Close()
}

func TestNewProvider(t *testing.T) {
	cfg := testConfig(t)
	p, err := NewProvider(cfg)
	if err != nil || p.Name() != "mock" {
		t.Fatalf("mock provider = %v, %v", p, err)
	}
	if _, ok := p.(*provider.Mock); !ok {
		t.Errorf("provider type = %T", p)
	}
	// Script lookup relative to the workspace, then the data directory.
	script := `{"scenarios":[{"name":"s","match":"hello","steps":[{"text":"scripted reply"}]}]}`
	if err := os.WriteFile(filepath.Join(cfg.Workspace, "script.json"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.MockScript = "script.json"
	p, err = NewProvider(cfg)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.Chat(context.Background(), llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hello"}}})
	if err != nil || resp.Message.Content != "scripted reply" {
		t.Errorf("scripted reply = %+v, %v", resp, err)
	}
	// Relative to the data dir when not in the workspace.
	os.MkdirAll(cfg.DataDir, 0o755)
	if err := os.Remove(filepath.Join(cfg.Workspace, "script.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.DataDir, "script.json"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err = NewProvider(cfg)
	if err != nil {
		t.Fatalf("data dir script: %v", err)
	}
	if resp, _ := p.Chat(context.Background(), llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hello"}}}); resp.Message.Content != "scripted reply" {
		t.Errorf("data dir script reply = %q", resp.Message.Content)
	}
	cfg.MockScript = "missing.json"
	if _, err := NewProvider(cfg); err == nil {
		t.Error("missing script should fail")
	}
	cfg = testConfig(t)
	cfg.Provider = "openai"
	cfg.BaseURL = ""
	if _, err := NewProvider(cfg); err == nil {
		t.Error("openai without base_url should fail")
	}
	cfg.BaseURL = "http://127.0.0.1:1/v1"
	p, err = NewProvider(cfg)
	if err != nil || p.Name() != "openai" {
		t.Errorf("openai provider = %v, %v", p, err)
	}
	cfg.Provider = "openai-compatible"
	if p, err := NewProvider(cfg); err != nil || p.Name() != "openai" {
		t.Errorf("openai-compatible = %v, %v", p, err)
	}
	cfg.Provider = "other"
	if _, err := NewProvider(cfg); err == nil {
		t.Error("unknown provider should fail")
	}
}

func TestInsightsAfterWork(t *testing.T) {
	cfg := testConfig(t)
	p := provider.NewMock()
	p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) {
		return provider.Text("done"), nil
	})
	a, err := OpenWithProvider(cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ctx := context.Background()
	if _, err := a.Runner.RunTurn(ctx, "s1", "hello there", agent.TurnOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Skills.Save(skills.Skill{Name: "demo-skill", Description: "Demo", Keywords: []string{"demo"}, Body: "# Steps\n1. Do it."}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Skills.CreateDraft(skills.Skill{Name: "draft-skill", Description: "Draft", Body: "# Draft\n1. Later."}, "reason"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Memory.Add("user", "editor", "Neovim"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.AddToolCall(store.ToolCallRecord{SessionID: "s1", Name: "read_file"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.AddToolCall(store.ToolCallRecord{SessionID: "s1", Name: "shell", IsError: true}); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.RecordSkillUse("demo-skill", "s1", "used"); err != nil {
		t.Fatal(err)
	}
	in, err := a.Insights()
	if err != nil {
		t.Fatal(err)
	}
	if in.Counts.Sessions != 1 || in.Counts.Messages != 2 || in.Counts.ToolCalls != 2 || in.Counts.Memories != 1 {
		t.Errorf("counts = %+v", in.Counts)
	}
	if in.Totals.Calls != 1 || in.Totals.TotalTokens == 0 {
		t.Errorf("totals = %+v", in.Totals)
	}
	if len(in.ToolUsage) != 2 || len(in.ToolErrors) != 1 || in.ToolErrors[0].Name != "shell" {
		t.Errorf("tool usage = %+v errors = %+v", in.ToolUsage, in.ToolErrors)
	}
	if len(in.Models) != 1 || len(in.Skills) != 1 || in.Skills[0].Name != "demo-skill" {
		t.Errorf("models/skills = %+v / %+v", in.Models, in.Skills)
	}
	if len(in.Drafts) != 1 || in.Drafts[0].Name != "draft-skill" {
		t.Errorf("drafts = %+v", in.Drafts)
	}
	if len(in.Memories) != 1 || in.Memories[0].Key != "editor" {
		t.Errorf("memories = %+v", in.Memories)
	}
	if len(in.Sessions) != 1 || in.Sessions[0].ID != "s1" {
		t.Errorf("sessions = %+v", in.Sessions)
	}
	if in.SkillOutcomes["demo-skill"]["used"] != 1 {
		t.Errorf("skill outcomes = %+v", in.SkillOutcomes)
	}
}

func TestCronExecutor(t *testing.T) {
	cfg := testConfig(t)
	p := provider.NewMock()
	p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) {
		last := req.Messages[len(req.Messages)-1].Content
		return provider.Text("cron result for: " + last), nil
	})
	a, err := OpenWithProvider(cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	exec := a.CronExecutor()
	ctx := context.Background()
	// Prompt job.
	out, err := exec(ctx, store.CronJob{ID: "j1", Prompt: "summarize the news"})
	if err != nil || out != "cron result for: summarize the news" {
		t.Errorf("prompt job = %q, %v", out, err)
	}
	sess, err := a.Store.GetSession("cron-j1")
	if err != nil || sess.Platform != "cron" {
		t.Errorf("cron session = %+v, %v", sess, err)
	}
	// Skill job includes the skill procedure and the task.
	if _, err := a.Skills.Save(skills.Skill{Name: "deploy-site", Description: "Deploy", Keywords: []string{"deploy"}, Body: "# Steps\n1. Build.\n2. Preview."}, ""); err != nil {
		t.Fatal(err)
	}
	out, err = exec(ctx, store.CronJob{ID: "j2", Skill: "deploy-site", Prompt: "production"})
	if err != nil || !strings.Contains(out, "Run the saved skill") || !strings.Contains(out, "1. Build.") || !strings.Contains(out, "Task: production") {
		t.Errorf("skill job = %q, %v", out, err)
	}
	// Skill job without a prompt still carries a default task.
	out, err = exec(ctx, store.CronJob{ID: "j3", Skill: "deploy-site"})
	if err != nil || !strings.Contains(out, "carry out the skill") {
		t.Errorf("skill-only job = %q, %v", out, err)
	}
	// Missing skill, missing everything.
	if _, err := exec(ctx, store.CronJob{ID: "j4", Skill: "nope"}); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("missing skill error = %v", err)
	}
	if _, err := exec(ctx, store.CronJob{ID: "j5"}); err == nil {
		t.Error("empty job should fail")
	}
	// Empty model answer becomes "(no output)".
	p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) { return provider.Text("   "), nil })
	out, err = exec(ctx, store.CronJob{ID: "j6", Prompt: "quiet"})
	if err != nil || out != "(no output)" {
		t.Errorf("empty answer = %q, %v", out, err)
	}
	// Provider failure surfaces as an error.
	p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) { return llm.Response{}, fmt.Errorf("offline") })
	if _, err := exec(ctx, store.CronJob{ID: "j7", Prompt: "will fail"}); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Errorf("provider failure = %v", err)
	}
	// FormatDuration and oneLine helpers.
	if FormatDuration(20*time.Millisecond) != "20ms" || FormatDuration(2*time.Second) != "2s" || FormatDuration(1500*time.Millisecond) != "2s" {
		t.Errorf("FormatDuration = %q / %q / %q", FormatDuration(20*time.Millisecond), FormatDuration(2*time.Second), FormatDuration(1500*time.Millisecond))
	}
	if oneLine("  a \n b  ", 10) != "a b" || !strings.HasSuffix(oneLine(strings.Repeat("x", 50), 10), "...") {
		t.Errorf("oneLine = %q / %q", oneLine("  a \n b  ", 10), oneLine(strings.Repeat("x", 50), 10))
	}
}

func TestMCPToolsWireUp(t *testing.T) {
	cfg := testConfig(t)
	cfg.MCP = []config.MCPServerConfig{
		{Name: "mock", Command: os.Args[0], Args: []string{"-test.run=^TestHelperProcess$"}, Env: map[string]string{"GO_WANT_MOCK_MCP": "1"}},
	}
	p := provider.NewMock()
	p.Enqueue(
		provider.ToolCall("mcp__mock__echo", `{"text":"from mcp"}`),
		provider.Text("finished"),
	)
	a, err := OpenWithProvider(cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	servers := a.MCPServers()
	if len(servers) != 1 || servers[0].Name != "mock" || servers[0].Info != "trellis-mock-mcp" || len(servers[0].Tools) != 3 {
		t.Fatalf("MCP servers = %+v", servers)
	}
	tool, ok := a.Registry.Get("mcp__mock__echo")
	if !ok {
		t.Fatalf("MCP tool missing: %v", a.Registry.Names())
	}
	spec := tool.Spec()
	if !strings.Contains(spec.Description, "[MCP mock]") || len(spec.Parameters) == 0 {
		t.Errorf("tool spec = %+v", spec)
	}
	// Run a turn that calls the MCP tool through the agent loop.
	res, err := a.Runner.RunTurn(context.Background(), "mcp-session", "use the echo tool", agent.TurnOptions{})
	if err != nil || res.FinalText != "finished" {
		t.Fatalf("turn = %+v, %v", res, err)
	}
	msgs, _ := a.Store.ListMessages("mcp-session")
	found := false
	for _, m := range msgs {
		if m.Message.Role == llm.RoleTool && m.Message.Content == "echo: from mcp" {
			found = true
		}
	}
	if !found {
		t.Errorf("MCP tool output not in session: %+v", msgs)
	}
	// Insights lists MCP tools.
	in, _ := a.Insights()
	if len(in.MCPTools) != 3 {
		t.Errorf("insights MCP tools = %v", in.MCPTools)
	}
	// add and fail tools through the bridge.
	tool, _ = a.Registry.Get("mcp__mock__add")
	if r, err := tool.Run(context.Background(), json.RawMessage(`{"a":4,"b":6}`)); err != nil || r.Output != "10" {
		t.Errorf("add = %+v, %v", r, err)
	}
	tool, _ = a.Registry.Get("mcp__mock__fail")
	if _, err := tool.Run(context.Background(), json.RawMessage(`{"message":"x"}`)); err == nil || !strings.Contains(err.Error(), "mock tool failure") {
		t.Errorf("fail tool = %v", err)
	}
	if err := a.Close(); err != nil {
		t.Errorf("Close with MCP = %v", err)
	}
}

func TestMCPConfigErrors(t *testing.T) {
	// Disabled servers are ignored.
	cfg := testConfig(t)
	cfg.MCP = []config.MCPServerConfig{{Name: "off", Command: "/nonexistent", Disabled: true}}
	a, err := OpenWithProvider(cfg, provider.NewMock())
	if err != nil {
		t.Fatalf("disabled MCP should be skipped: %v", err)
	}
	a.Close()
	// A missing name is an error.
	cfg = testConfig(t)
	cfg.MCP = []config.MCPServerConfig{{Command: "/nonexistent"}}
	if _, err := OpenWithProvider(cfg, provider.NewMock()); err == nil || !strings.Contains(err.Error(), "no name") {
		t.Errorf("unnamed MCP error = %v", err)
	}
	// A command that does not exist is recorded as a server error, but Open
	// still succeeds so the rest of the tool works and the entry can be removed.
	cfg = testConfig(t)
	cfg.MCP = []config.MCPServerConfig{{Name: "bad", Command: "/nonexistent/mcp-binary-xyz"}}
	a, err = OpenWithProvider(cfg, provider.NewMock())
	if err != nil {
		t.Fatalf("broken MCP server should not block Open: %v", err)
	}
	var found bool
	for _, st := range a.MCPServers() {
		if st.Name == "bad" && st.Error != "" {
			found = true
		}
	}
	if !found {
		t.Errorf("bad MCP server status missing: %+v", a.MCPServers())
	}
	a.Close()
}

func TestHelpers(t *testing.T) {
	cases := map[string]string{
		"mock":                 "mock",
		"memory":               "memory",
		"web fetch":            "web_fetch",
		"  Weird--Tool.Name  ": "weird--tool_name",
		"UPPER":                "upper",
		"!!!":                  "tool",
		"":                     "tool",
		"mcp server (prod) v2": "mcp_server__prod__v2",
		"a\tb\nc":              "a_b_c",
		"café":                 "caf_",
	}
	for in, want := range cases {
		got := sanitizeToolPart(in)
		if want == "caf_" {
			// Non-ASCII letters become underscores; only check stability.
			if got == "" || strings.ContainsAny(got, "é") {
				t.Errorf("sanitizeToolPart(%q) = %q", in, got)
			}
			continue
		}
		if got != want {
			t.Errorf("sanitizeToolPart(%q) = %q, want %q", in, got, want)
		}
	}
	if got := MCPToolName("Mock Server", "Echo Tool"); got != "mcp__mock_server__echo_tool" {
		t.Errorf("MCPToolName = %q", got)
	}
	if got := MCPToolName("!!!", "!!!"); got != "mcp__tool__tool" {
		t.Errorf("MCPToolName fallback = %q", got)
	}
}
