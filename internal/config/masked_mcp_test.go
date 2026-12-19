package config

import (
	"strings"
	"testing"
)

func TestMaskedHidesMCPEnvValues(t *testing.T) {
	cfg := Default()
	cfg.APIKey = "sk-real-api-key-123456"
	cfg.MCP = []MCPServerConfig{{
		Name:    "github",
		Command: "mcp-github",
		Env:     map[string]string{"GITHUB_TOKEN": "ghp_supersecretvalue1234567890", "LOG_LEVEL": "debug"},
	}}
	m := cfg.Masked()
	if m.MCP[0].Env["GITHUB_TOKEN"] != "[REDACTED]" || m.MCP[0].Env["LOG_LEVEL"] != "[REDACTED]" {
		t.Fatalf("MCP env not masked: %+v", m.MCP[0].Env)
	}
	// The original config must not be changed by masking.
	if cfg.MCP[0].Env["GITHUB_TOKEN"] != "ghp_supersecretvalue1234567890" {
		t.Fatal("Masked mutated the original config")
	}
}

func TestDefaultPolicyAllowsNoCat(t *testing.T) {
	cfg := Default()
	found := false
	for _, r := range cfg.Approval.Rules {
		if strings.HasPrefix(r.Pattern, "cat") {
			found = true
		}
	}
	if found {
		t.Error("default policy should not allow cat *")
	}
}
