// Package config loads and saves the Trellis configuration. The data
// directory is ~/.trellis unless TRELLIS_HOME points somewhere else.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/verkstaddev/trellis/internal/security"
)

// ApprovalConfig re-exports the security policy shape for JSON config.
type ApprovalConfig = security.ApprovalConfig

// SandboxConfig controls where file tools may read and write.
type SandboxConfig struct {
	ExtraPaths        []string `json:"extra_paths,omitempty"`
	AllowAll          bool     `json:"allow_all,omitempty"`
	AllowPrivateFetch bool     `json:"allow_private_fetch,omitempty"`
}

// LearningConfig controls automatic skill drafting.
type LearningConfig struct {
	Enabled    bool `json:"enabled"`
	MinSteps   int  `json:"min_steps"`
	AutoAccept bool `json:"auto_accept"`
}

// MemoryConfig controls memory nudges.
type MemoryConfig struct {
	Enabled    bool `json:"enabled"`
	NudgeEvery int  `json:"nudge_every"`
}

// TelegramConfig configures the Telegram adapter.
type TelegramConfig struct {
	Enabled       bool   `json:"enabled"`
	Token         string `json:"token,omitempty"`
	BaseURL       string `json:"base_url,omitempty"`
	WebhookSecret string `json:"webhook_secret,omitempty"`
	Poll          bool   `json:"poll"`
}

// DiscordConfig configures the Discord adapter. Sending uses a webhook URL
// and/or channel REST calls. Reading uses channel REST polling with a bot
// token.
type DiscordConfig struct {
	Enabled       bool     `json:"enabled"`
	BotToken      string   `json:"bot_token,omitempty"`
	WebhookURL    string   `json:"webhook_url,omitempty"`
	ChannelIDs    []string `json:"channel_ids,omitempty"`
	BaseURL       string   `json:"base_url,omitempty"`
	PollSeconds   int      `json:"poll_seconds,omitempty"`
	WebhookSecret string   `json:"webhook_secret,omitempty"`
}

// WebhookConfig configures one named generic webhook.
type WebhookConfig struct {
	Secret      string `json:"secret,omitempty"`       // inbound HMAC/token secret
	OutboundURL string `json:"outbound_url,omitempty"` // where cron results and replies are posted
}

// GatewayConfig configures the messaging gateway process.
type GatewayConfig struct {
	Enabled           bool                     `json:"enabled"`
	Addr              string                   `json:"addr"`
	Allow             map[string][]string      `json:"allow,omitempty"` // platform -> user ids; "*" allows all
	PerChat           bool                     `json:"per_chat,omitempty"`
	TranscribeCommand string                   `json:"transcribe_command,omitempty"`
	Telegram          TelegramConfig           `json:"telegram"`
	Discord           DiscordConfig            `json:"discord"`
	Webhooks          map[string]WebhookConfig `json:"webhooks,omitempty"`
}

// CronConfig controls scheduler catch-up behaviour.
type CronConfig struct {
	Missed string `json:"missed"` // "run" runs a missed job once on start, "skip" ignores it
}

// SSHConfig configures the SSH shell backend.
type SSHConfig struct {
	Host      string `json:"host,omitempty"`
	User      string `json:"user,omitempty"`
	Port      int    `json:"port,omitempty"`
	KeyFile   string `json:"key_file,omitempty"`
	RemoteDir string `json:"remote_dir,omitempty"`
}

// DockerConfig configures the Docker shell backend.
type DockerConfig struct {
	Image   string `json:"image,omitempty"`
	Network string `json:"network,omitempty"`
	CPUs    string `json:"cpus,omitempty"`
	Memory  string `json:"memory,omitempty"`
}

// BackendConfig chooses where the shell tool runs and which env vars reach it.
type BackendConfig struct {
	Type           string       `json:"type"` // local, docker, ssh
	EnvAllow       []string     `json:"env_allow,omitempty"`
	TimeoutSeconds int          `json:"timeout_seconds,omitempty"`
	Docker         DockerConfig `json:"docker"`
	SSH            SSHConfig    `json:"ssh"`
}

// MCPServerConfig is one stdio MCP server.
type MCPServerConfig struct {
	Name     string            `json:"name"`
	Command  string            `json:"command"`
	Args     []string          `json:"args,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	Disabled bool              `json:"disabled,omitempty"`
}

// ServeConfig configures the status page.
type ServeConfig struct {
	Addr  string `json:"addr"`
	Token string `json:"token,omitempty"`
}

// Config is the full Trellis configuration. DataDir is computed at load time
// and is never read from the file.
type Config struct {
	Provider    string            `json:"provider"` // mock, openai
	BaseURL     string            `json:"base_url"`
	APIKey      string            `json:"api_key,omitempty"`
	Model       string            `json:"model"`
	MaxTokens   int               `json:"max_tokens"`
	Temperature float64           `json:"temperature"`
	MaxSteps    int               `json:"max_steps"`
	Workspace   string            `json:"workspace,omitempty"`
	Approval    ApprovalConfig    `json:"approval"`
	Sandbox     SandboxConfig     `json:"sandbox"`
	Learning    LearningConfig    `json:"learning"`
	Memory      MemoryConfig      `json:"memory"`
	Gateway     GatewayConfig     `json:"gateway"`
	Cron        CronConfig        `json:"cron"`
	Backend     BackendConfig     `json:"backend"`
	MCP         []MCPServerConfig `json:"mcp,omitempty"`
	Serve       ServeConfig       `json:"serve"`
	MaxDepth    int               `json:"max_depth"`
	MaxChildren int               `json:"max_children"`
	MockScript  string            `json:"mock_script,omitempty"`

	// Runtime fields, not saved to disk.
	DataDir string `json:"-"`
	Home    string `json:"-"`
}

const (
	// DefaultBaseURL is the default OpenAI-compatible endpoint.
	DefaultBaseURL = "https://api.openai.com/v1"
	// DefaultModel is used when the config does not name one.
	DefaultModel = "gpt-4o-mini"
)

// Default returns a config that works offline with the mock provider.
func Default() *Config {
	return &Config{
		Provider:    "mock",
		BaseURL:     DefaultBaseURL,
		Model:       DefaultModel,
		MaxTokens:   2048,
		Temperature: 0.2,
		MaxSteps:    24,
		Approval:    security.DefaultPolicy(),
		Learning:    LearningConfig{Enabled: true, MinSteps: 4},
		Memory:      MemoryConfig{Enabled: true, NudgeEvery: 8},
		Gateway: GatewayConfig{
			Addr:     "127.0.0.1:8790",
			Allow:    map[string][]string{},
			Telegram: TelegramConfig{BaseURL: "https://api.telegram.org", Poll: true},
			Discord:  DiscordConfig{BaseURL: "https://discord.com/api/v10", PollSeconds: 3},
			Webhooks: map[string]WebhookConfig{},
		},
		Cron:        CronConfig{Missed: "run"},
		Backend:     BackendConfig{Type: "local", TimeoutSeconds: 120, Docker: DockerConfig{Image: "golang:1.23-alpine", Network: "none"}},
		Serve:       ServeConfig{Addr: "127.0.0.1:8787"},
		MaxDepth:    2,
		MaxChildren: 6,
	}
}

// HomeDir returns the Trellis data directory, honouring TRELLIS_HOME.
func HomeDir() string {
	if h := strings.TrimSpace(os.Getenv("TRELLIS_HOME")); h != "" {
		if abs, err := filepath.Abs(h); err == nil {
			return abs
		}
		return h
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = "."
	}
	return filepath.Join(home, ".trellis")
}

// Path returns the config file path for a data directory.
func Path(dataDir string) string { return filepath.Join(dataDir, "config.json") }

// Load reads the config file (or defaults when missing) and applies env
// overrides. The returned config always has DataDir and Workspace set.
func Load() (*Config, error) {
	dir := HomeDir()
	if err := security.EnsureDir(dir); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	cfg := Default()
	if raw, err := os.ReadFile(Path(dir)); err == nil {
		if err := json.Unmarshal(raw, cfg); err != nil {
			return nil, fmt.Errorf("parse %s: %w", Path(dir), err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read config: %w", err)
	}
	cfg.DataDir = dir
	applyEnv(cfg)
	if strings.TrimSpace(cfg.Workspace) == "" {
		if wd, err := os.Getwd(); err == nil {
			cfg.Workspace = wd
		} else {
			cfg.Workspace = "."
		}
	}
	if len(cfg.Approval.Rules) == 0 && cfg.Approval.Default == "" {
		cfg.Approval = security.DefaultPolicy()
	}
	return cfg, cfg.Validate()
}

func applyEnv(cfg *Config) {
	if v := os.Getenv("TRELLIS_PROVIDER"); v != "" {
		cfg.Provider = v
	}
	if v := os.Getenv("TRELLIS_BASE_URL"); v != "" {
		cfg.BaseURL = v
	}
	if v := os.Getenv("TRELLIS_MODEL"); v != "" {
		cfg.Model = v
	}
	if v := os.Getenv("TRELLIS_API_KEY"); v != "" {
		cfg.APIKey = v
	} else if cfg.APIKey == "" {
		if v := os.Getenv("OPENAI_API_KEY"); v != "" && cfg.Provider != "mock" {
			cfg.APIKey = v
		}
	}
	if v := os.Getenv("TRELLIS_WORKSPACE"); v != "" {
		cfg.Workspace = v
	}
}

// Validate checks the fields that other packages rely on.
func (c *Config) Validate() error {
	switch c.Provider {
	case "mock", "openai", "openai-compatible":
	default:
		return fmt.Errorf("unknown provider %q (use mock or openai)", c.Provider)
	}
	if c.MaxSteps < 1 {
		c.MaxSteps = 1
	}
	if c.MaxDepth < 1 {
		c.MaxDepth = 1
	}
	if c.MaxChildren < 1 {
		c.MaxChildren = 1
	}
	if c.Learning.MinSteps < 1 {
		c.Learning.MinSteps = 1
	}
	if c.Memory.NudgeEvery < 1 {
		c.Memory.NudgeEvery = 1
	}
	if c.Backend.Type == "" {
		c.Backend.Type = "local"
	}
	switch c.Backend.Type {
	case "local", "docker", "ssh":
	default:
		return fmt.Errorf("unknown backend %q (use local, docker or ssh)", c.Backend.Type)
	}
	if c.Cron.Missed == "" {
		c.Cron.Missed = "run"
	}
	if c.Cron.Missed != "run" && c.Cron.Missed != "skip" {
		return fmt.Errorf("cron.missed must be run or skip")
	}
	if _, err := security.NewPolicy(c.Approval); err != nil {
		return err
	}
	return nil
}

// Save writes the config with user-only permissions.
func (c *Config) Save() error {
	if c.DataDir == "" {
		c.DataDir = HomeDir()
	}
	if err := security.EnsureDir(c.DataDir); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := Path(c.DataDir) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, Path(c.DataDir))
}

// MemoryDir is where MEMORY.md and USER.md live.
func (c *Config) MemoryDir() string { return c.DataDir }

// SkillsDir is where SKILL.md folders and drafts live.
func (c *Config) SkillsDir() string { return filepath.Join(c.DataDir, "skills") }

// DBPath is the SQLite database path.
func (c *Config) DBPath() string { return filepath.Join(c.DataDir, "trellis.db") }

// CronLogPath is the local delivery log for cron jobs.
func (c *Config) CronLogPath() string { return filepath.Join(c.DataDir, "cron.log") }

// SandboxHome is the home sandbox root that is always writable.
func (c *Config) SandboxHome() string { return filepath.Join(c.DataDir, "sandbox") }

// Masked returns a copy safe for display: the API key and tokens are hidden.
func (c *Config) Masked() *Config {
	cp := *c
	if cp.APIKey != "" {
		cp.APIKey = "[REDACTED]"
	}
	cp.Gateway.Telegram.Token = mask(cp.Gateway.Telegram.Token)
	cp.Gateway.Telegram.WebhookSecret = mask(cp.Gateway.Telegram.WebhookSecret)
	cp.Gateway.Discord.BotToken = mask(cp.Gateway.Discord.BotToken)
	cp.Gateway.Discord.WebhookURL = mask(cp.Gateway.Discord.WebhookURL)
	cp.Gateway.Discord.WebhookSecret = mask(cp.Gateway.Discord.WebhookSecret)
	cp.Serve.Token = mask(cp.Serve.Token)
	hooks := make(map[string]WebhookConfig, len(cp.Gateway.Webhooks))
	for k, v := range cp.Gateway.Webhooks {
		v.Secret = mask(v.Secret)
		hooks[k] = v
	}
	cp.Gateway.Webhooks = hooks
	if len(cp.MCP) > 0 {
		servers := make([]MCPServerConfig, len(cp.MCP))
		for i, sc := range cp.MCP {
			if len(sc.Env) > 0 {
				env := make(map[string]string, len(sc.Env))
				for k, v := range sc.Env {
					env[k] = mask(v)
				}
				sc.Env = env
			}
			servers[i] = sc
		}
		cp.MCP = servers
	}
	return &cp
}

func mask(s string) string {
	if s == "" {
		return ""
	}
	return "[REDACTED]"
}
