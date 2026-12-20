package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/verkstaddev/trellis/internal/security"
)

func TestDefault(t *testing.T) {
	c := Default()
	if c.Provider != "mock" {
		t.Errorf("provider = %q", c.Provider)
	}
	if c.MaxSteps != 24 || c.MaxTokens != 2048 {
		t.Errorf("defaults = %d steps, %d tokens", c.MaxSteps, c.MaxTokens)
	}
	if !c.Learning.Enabled || c.Learning.AutoAccept {
		t.Errorf("learning defaults = %+v", c.Learning)
	}
	if !c.Memory.Enabled || c.Memory.NudgeEvery != 8 {
		t.Errorf("memory defaults = %+v", c.Memory)
	}
	if c.Cron.Missed != "run" {
		t.Errorf("cron missed = %q", c.Cron.Missed)
	}
	if c.Backend.Type != "local" || c.Backend.Docker.Network != "none" {
		t.Errorf("backend defaults = %+v", c.Backend)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("default config invalid: %v", err)
	}
}

func TestHomeDirAndEnv(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TRELLIS_HOME", home)
	if got := HomeDir(); got != home {
		t.Fatalf("HomeDir = %q, want %q", got, home)
	}
	t.Setenv("TRELLIS_PROVIDER", "openai")
	t.Setenv("TRELLIS_BASE_URL", "http://localhost:9999/v1")
	t.Setenv("TRELLIS_MODEL", "local-model")
	t.Setenv("TRELLIS_API_KEY", "sk-test-key-1234567890")
	t.Setenv("TRELLIS_WORKSPACE", filepath.Join(home, "ws"))
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != "openai" || cfg.BaseURL != "http://localhost:9999/v1" || cfg.Model != "local-model" {
		t.Fatalf("env overrides not applied: %+v", cfg)
	}
	if cfg.APIKey != "sk-test-key-1234567890" {
		t.Fatalf("api key override = %q", cfg.APIKey)
	}
	if cfg.Workspace != filepath.Join(home, "ws") {
		t.Fatalf("workspace = %q", cfg.Workspace)
	}
	if cfg.DataDir != home {
		t.Fatalf("data dir = %q", cfg.DataDir)
	}
}

func TestOpenAIKeyFallback(t *testing.T) {
	t.Setenv("TRELLIS_HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "sk-from-openai-env-123456")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.APIKey != "" {
		t.Fatalf("mock provider should not pick up OPENAI_API_KEY, got %q", cfg.APIKey)
	}
	t.Setenv("TRELLIS_PROVIDER", "openai")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.APIKey != "sk-from-openai-env-123456" {
		t.Fatalf("openai provider should pick up OPENAI_API_KEY, got %q", cfg.APIKey)
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TRELLIS_HOME", home)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Provider = "openai"
	cfg.APIKey = "sk-abcdefghijklmnopqrst"
	cfg.Model = "gpt-test"
	cfg.Workspace = filepath.Join(home, "work")
	cfg.Learning.AutoAccept = true
	cfg.Gateway.Telegram.Enabled = true
	cfg.Gateway.Telegram.Token = "123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw"
	cfg.MCP = []MCPServerConfig{{Name: "mock", Command: "mock-mcp", Args: []string{"--x"}}}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(Path(home))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("config mode = %o, want 600", fi.Mode().Perm())
		}
	}
	// Environment from other tests must not leak into this load.
	t.Setenv("TRELLIS_PROVIDER", "")
	t.Setenv("TRELLIS_MODEL", "")
	t.Setenv("TRELLIS_API_KEY", "")
	t.Setenv("TRELLIS_WORKSPACE", "")
	t.Setenv("OPENAI_API_KEY", "")
	loaded, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Provider != "openai" || loaded.APIKey != "sk-abcdefghijklmnopqrst" || loaded.Model != "gpt-test" {
		t.Fatalf("round trip lost provider settings: %+v", loaded)
	}
	if loaded.Workspace != filepath.Join(home, "work") || !loaded.Learning.AutoAccept {
		t.Fatalf("round trip lost flags: %+v", loaded)
	}
	if !loaded.Gateway.Telegram.Enabled || loaded.Gateway.Telegram.Token == "" {
		t.Fatalf("round trip lost telegram: %+v", loaded.Gateway.Telegram)
	}
	if len(loaded.MCP) != 1 || loaded.MCP[0].Name != "mock" || len(loaded.MCP[0].Args) != 1 {
		t.Fatalf("round trip lost mcp: %+v", loaded.MCP)
	}
	// Missing fields fall back to defaults, not zero values.
	if err := os.WriteFile(Path(home), []byte(`{"provider":"mock","max_steps":7}`), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded2, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded2.MaxSteps != 7 {
		t.Fatalf("max_steps = %d, want 7", loaded2.MaxSteps)
	}
	if loaded2.Memory.NudgeEvery != 8 || !loaded2.Learning.Enabled {
		t.Fatalf("missing fields should keep defaults: %+v", loaded2)
	}
	if _, err := os.Stat(filepath.Join(home, "sandbox")); err == nil {
		// sandbox is created by the app, not config.Load; nothing to check here
	}
}

func TestLoadInvalidJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TRELLIS_HOME", home)
	if err := os.WriteFile(Path(home), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "parse") {
		t.Fatalf("invalid json error = %v", err)
	}
}

func TestValidate(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
		wantOK bool
	}{
		{"default", func(c *Config) {}, true},
		{"bad provider", func(c *Config) { c.Provider = "mystery" }, false},
		{"openai compatible", func(c *Config) { c.Provider = "openai-compatible" }, true},
		{"bad backend", func(c *Config) { c.Backend.Type = "wasm" }, false},
		{"ssh backend", func(c *Config) { c.Backend.Type = "ssh" }, true},
		{"docker backend", func(c *Config) { c.Backend.Type = "docker" }, true},
		{"bad missed", func(c *Config) { c.Cron.Missed = "later" }, false},
		{"skip missed", func(c *Config) { c.Cron.Missed = "skip" }, true},
		{"bad approval", func(c *Config) { c.Approval.Rules = []security.Rule{{Pattern: "x", Action: "sometimes"}} }, false},
		{"zero limits get clamped", func(c *Config) {
			c.MaxSteps = 0
			c.MaxDepth = 0
			c.MaxChildren = 0
			c.Learning.MinSteps = 0
			c.Memory.NudgeEvery = 0
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := Default()
			tc.mutate(c)
			err := c.Validate()
			if tc.wantOK && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.wantOK && err == nil {
				t.Fatal("expected an error")
			}
		})
	}
	c := Default()
	c.MaxSteps, c.MaxDepth, c.MaxChildren, c.Learning.MinSteps, c.Memory.NudgeEvery = 0, 0, 0, 0, 0
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.MaxSteps != 1 || c.MaxDepth != 1 || c.MaxChildren != 1 || c.Learning.MinSteps != 1 || c.Memory.NudgeEvery != 1 {
		t.Fatalf("clamping failed: %+v", c)
	}
}

func TestMasked(t *testing.T) {
	c := Default()
	c.APIKey = "sk-secret-1234567890"
	c.Gateway.Telegram.Token = "tg-secret"
	c.Gateway.Telegram.WebhookSecret = "tg-hook"
	c.Gateway.Discord.BotToken = "dc-bot"
	c.Gateway.Discord.WebhookURL = "https://discord.com/api/webhooks/1/secret"
	c.Gateway.Discord.WebhookSecret = "dc-hook"
	c.Gateway.Webhooks = map[string]WebhookConfig{"deploy": {Secret: "s3cret", OutboundURL: "https://hook.test/x"}}
	c.Serve.Token = "serve-token"
	m := c.Masked()
	if m.APIKey == c.APIKey || m.APIKey != "[REDACTED]" {
		t.Errorf("api key not masked: %q", m.APIKey)
	}
	if m.Gateway.Telegram.Token == c.Gateway.Telegram.Token || m.Gateway.Discord.BotToken != "[REDACTED]" {
		t.Errorf("gateway tokens not masked: %+v", m.Gateway)
	}
	if m.Serve.Token != "[REDACTED]" {
		t.Errorf("serve token = %q", m.Serve.Token)
	}
	if m.Gateway.Webhooks["deploy"].Secret != "[REDACTED]" {
		t.Errorf("webhook secret = %q", m.Gateway.Webhooks["deploy"].Secret)
	}
	if m.Gateway.Webhooks["deploy"].OutboundURL == "" {
		t.Error("outbound URL should stay visible")
	}
	// Original config must not be mutated.
	if c.APIKey != "sk-secret-1234567890" {
		t.Error("Masked mutated the original config")
	}
	empty := Default().Masked()
	if empty.APIKey != "" || empty.Serve.Token != "" {
		t.Errorf("empty secrets should stay empty: %+v", empty)
	}
}

func TestPaths(t *testing.T) {
	c := Default()
	c.DataDir = filepath.Join("x", "data")
	if c.DBPath() != filepath.Join("x", "data", "trellis.db") {
		t.Errorf("DBPath = %q", c.DBPath())
	}
	if c.SkillsDir() != filepath.Join("x", "data", "skills") {
		t.Errorf("SkillsDir = %q", c.SkillsDir())
	}
	if c.CronLogPath() != filepath.Join("x", "data", "cron.log") {
		t.Errorf("CronLogPath = %q", c.CronLogPath())
	}
	if c.SandboxHome() != filepath.Join("x", "data", "sandbox") {
		t.Errorf("SandboxHome = %q", c.SandboxHome())
	}
	if c.MemoryDir() != c.DataDir {
		t.Errorf("MemoryDir = %q", c.MemoryDir())
	}
}
