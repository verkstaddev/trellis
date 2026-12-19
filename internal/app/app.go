// Package app wires config, store, skills, memory, tools, backends and the
// agent runner into one object used by every CLI command and by the gateway
// and cron scheduler.
package app

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/auzzybuilds/trellis/internal/agent"
	"github.com/auzzybuilds/trellis/internal/backend"
	"github.com/auzzybuilds/trellis/internal/config"
	"github.com/auzzybuilds/trellis/internal/llm"
	"github.com/auzzybuilds/trellis/internal/memory"
	"github.com/auzzybuilds/trellis/internal/provider"
	"github.com/auzzybuilds/trellis/internal/security"
	"github.com/auzzybuilds/trellis/internal/skills"
	"github.com/auzzybuilds/trellis/internal/store"
	"github.com/auzzybuilds/trellis/internal/tools"
)

// App is a fully wired Trellis instance. Close it to release the database and
// MCP server processes.
type App struct {
	Cfg      *config.Config
	Store    *store.Store
	Skills   *skills.Manager
	Memory   *memory.Manager
	Runtime  *tools.Runtime
	Registry *tools.Registry
	Runner   *agent.Runner
	Provider llm.Provider
	Backend  backend.Backend
	Policy   *security.Policy
	Sandbox  *security.Sandbox

	closers []io.Closer

	mcpServers []MCPStatus
}

// NewProvider builds the configured model provider.
func NewProvider(cfg *config.Config) (llm.Provider, error) {
	switch cfg.Provider {
	case "mock":
		m := provider.NewMock()
		if strings.TrimSpace(cfg.MockScript) != "" {
			path := cfg.MockScript
			if !filepath.IsAbs(path) {
				candidate := filepath.Join(cfg.Workspace, path)
				if _, err := os.Stat(candidate); err == nil {
					path = candidate
				} else {
					path = filepath.Join(cfg.DataDir, path)
				}
			}
			script, err := provider.LoadScript(path)
			if err != nil {
				return nil, err
			}
			m.SetScript(script)
		}
		return m, nil
	case "openai", "openai-compatible":
		if strings.TrimSpace(cfg.BaseURL) == "" {
			return nil, errors.New("provider needs base_url")
		}
		return provider.NewOpenAI(cfg.BaseURL, cfg.APIKey), nil
	default:
		return nil, fmt.Errorf("unknown provider %q (use mock or openai)", cfg.Provider)
	}
}

// Open builds an App from config. It creates the data directory, opens the
// database, loads skills and memory, connects configured MCP servers and
// prepares the agent runner.
func Open(cfg *config.Config) (*App, error) {
	return openApp(cfg, nil)
}

// OpenWithProvider is Open with an injected provider (tests, evals and
// embedded use). The provider still comes from configuration in normal use.
func OpenWithProvider(cfg *config.Config, p llm.Provider) (*App, error) {
	if p == nil {
		return nil, errors.New("app: injected provider is nil")
	}
	return openApp(cfg, p)
}

func openApp(cfg *config.Config, injected llm.Provider) (*App, error) {
	if cfg == nil {
		return nil, errors.New("app: nil config")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := security.EnsureDir(cfg.DataDir); err != nil {
		return nil, err
	}
	policy, err := security.NewPolicy(cfg.Approval)
	if err != nil {
		return nil, err
	}
	if err := security.EnsureDir(cfg.SandboxHome()); err != nil {
		return nil, err
	}
	extra := append([]string{}, cfg.Sandbox.ExtraPaths...)
	extra = append(extra, cfg.SandboxHome())
	sandbox, err := security.NewSandbox(cfg.Workspace, extra...)
	if err != nil {
		return nil, err
	}
	sandbox.AllowAll = cfg.Sandbox.AllowAll

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return nil, err
	}
	a := &App{Cfg: cfg, Store: st, Policy: policy, Sandbox: sandbox}
	fail := func(err error) (*App, error) {
		_ = a.Close()
		return nil, err
	}

	p := injected
	if p == nil {
		p, err = NewProvider(cfg)
		if err != nil {
			return fail(err)
		}
	}
	a.Provider = p
	a.Skills = skills.New(cfg.SkillsDir())
	a.Memory = memory.New(st, cfg.MemoryDir())
	if err := a.Memory.Render(); err != nil {
		return fail(fmt.Errorf("render memory files: %w", err))
	}
	if err := security.EnsureDir(cfg.SkillsDir()); err != nil {
		return fail(err)
	}
	b, err := backend.New(cfg.Backend, cfg.Workspace)
	if err != nil {
		return fail(err)
	}
	a.Backend = b
	a.Runtime = &tools.Runtime{
		Sandbox:           sandbox,
		Policy:            policy,
		Backend:           b,
		Memory:            a.Memory,
		Skills:            a.Skills,
		Store:             st,
		AllowPrivateFetch: cfg.Sandbox.AllowPrivateFetch,
	}
	runner, err := agent.New(agent.Options{
		Provider:    p,
		Model:       cfg.Model,
		MaxTokens:   cfg.MaxTokens,
		Temperature: cfg.Temperature,
		MaxSteps:    cfg.MaxSteps,
		Registry:    tools.NewRegistry(),
		Runtime:     a.Runtime,
		Store:       st,
		Skills:      a.Skills,
		Memory:      a.Memory,
		Learning:    cfg.Learning,
		MemoryCfg:   cfg.Memory,
		MaxDepth:    cfg.MaxDepth,
		MaxChildren: cfg.MaxChildren,
	})
	if err != nil {
		return fail(err)
	}
	a.Runner = runner
	a.Runtime.Subagents = runner
	a.Registry = tools.Build(a.Runtime)
	if err := a.connectMCP(); err != nil {
		return fail(err)
	}
	runner.SetRegistry(a.Registry)
	return a, nil
}

// Close releases MCP clients and the database.
func (a *App) Close() error {
	var firstErr error
	for i := len(a.closers) - 1; i >= 0; i-- {
		if err := a.closers[i].Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	a.closers = nil
	if a.Store != nil {
		if err := a.Store.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		a.Store = nil
	}
	return firstErr
}

// Insights summarizes usage and what the agent learned.
type Insights struct {
	Totals        store.UsageTotals         `json:"totals"`
	Counts        store.Counts              `json:"counts"`
	ToolUsage     []store.NameCount         `json:"tool_usage"`
	ToolErrors    []store.NameCount         `json:"tool_errors"`
	Models        []store.NameCount         `json:"models"`
	Skills        []skills.Skill            `json:"skills"`
	Drafts        []skills.Skill            `json:"drafts"`
	SkillOutcomes map[string]map[string]int `json:"skill_outcomes"`
	Memories      []store.Memory            `json:"memories"`
	Sessions      []store.Session           `json:"recent_sessions"`
	MCPTools      []string                  `json:"mcp_tools,omitempty"`
}

// Insights gathers usage, learning and memory data for /insights and the
// status page.
func (a *App) Insights() (Insights, error) {
	var in Insights
	var err error
	if in.Totals, err = a.Store.Totals(); err != nil {
		return in, err
	}
	if in.Counts, err = a.Store.Counts(); err != nil {
		return in, err
	}
	if in.ToolUsage, err = a.Store.ToolUsage(); err != nil {
		return in, err
	}
	if in.ToolErrors, err = a.Store.ToolErrors(); err != nil {
		return in, err
	}
	if in.Models, err = a.Store.UsageByModel(); err != nil {
		return in, err
	}
	if in.Skills, err = a.Skills.List(); err != nil {
		return in, err
	}
	if in.Drafts, err = a.Skills.Drafts(); err != nil {
		return in, err
	}
	if in.SkillOutcomes, err = a.Store.SkillUsageOutcomes(); err != nil {
		return in, err
	}
	if in.Memories, err = a.Memory.List(""); err != nil {
		return in, err
	}
	if in.Sessions, err = a.Store.ListSessions(20); err != nil {
		return in, err
	}
	for _, name := range a.Registry.Names() {
		if strings.HasPrefix(name, "mcp__") {
			in.MCPTools = append(in.MCPTools, name)
		}
	}
	return in, nil
}
