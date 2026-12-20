package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/verkstaddev/trellis/internal/llm"
	"github.com/verkstaddev/trellis/internal/mcp"
	"github.com/verkstaddev/trellis/internal/tools"
)

// ToolPrefix is the prefix for tools discovered from MCP servers.
const ToolPrefix = "mcp__"

func sanitizeToolPart(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case unicode.IsLetter(r) && r < 128, unicode.IsDigit(r) && r < 128, r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		out = "tool"
	}
	return out
}

// MCPToolName builds the registry name for an MCP tool.
func MCPToolName(server, tool string) string {
	return ToolPrefix + sanitizeToolPart(server) + "__" + sanitizeToolPart(tool)
}

// RegisterMCPTools lists the server's tools and registers each one with the
// registry. Tool calls are forwarded over the stdio client.
func RegisterMCPTools(reg *tools.Registry, server string, client *mcp.Client) ([]string, error) {
	list, err := client.ListTools()
	if err != nil {
		return nil, fmt.Errorf("list tools: %w", err)
	}
	var names []string
	for _, t := range list {
		tool := t
		name := MCPToolName(server, tool.Name)
		schema := tool.InputSchema
		if len(schema) == 0 || !json.Valid(schema) {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		desc := strings.TrimSpace(tool.Description)
		if desc == "" {
			desc = "Tool " + tool.Name + " from MCP server " + server + "."
		} else {
			desc = "[MCP " + server + "] " + desc
		}
		if len(desc) > 1000 {
			desc = desc[:1000] + "..."
		}
		spec := llm.ToolSpec{Name: name, Description: desc, Parameters: schema}
		err := reg.RegisterFunc(spec, func(ctx context.Context, args json.RawMessage) (tools.Result, error) {
			out, cerr := client.CallToolContext(ctx, tool.Name, args)
			if cerr != nil {
				return tools.Result{}, cerr
			}
			return tools.Result{Output: out, Display: "mcp " + server + "/" + tool.Name}, nil
		})
		if err != nil {
			return names, err
		}
		names = append(names, name)
	}
	return names, nil
}

// connectMCP starts every enabled MCP server from config and registers its
// tools. A server that fails to start or list tools does not stop Trellis:
// the failure is recorded with the server status (shown by `trellis mcp list`)
// and the rest of the program keeps working, so a broken entry can still be
// inspected and removed.
func (a *App) connectMCP() error {
	for _, sc := range a.Cfg.MCP {
		if sc.Disabled {
			continue
		}
		if strings.TrimSpace(sc.Name) == "" {
			return fmt.Errorf("mcp server has no name")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		client, err := mcp.StartContext(ctx, sc.Command, sc.Args, sc.Env)
		cancel()
		if err != nil {
			a.mcpServers = append(a.mcpServers, MCPStatus{Name: sc.Name, Command: sc.Command, Error: err.Error()})
			continue
		}
		names, err := RegisterMCPTools(a.Registry, sc.Name, client)
		if err != nil {
			_ = client.Close()
			a.mcpServers = append(a.mcpServers, MCPStatus{Name: sc.Name, Command: sc.Command, Error: err.Error()})
			continue
		}
		a.closers = append(a.closers, client)
		a.mcpServers = append(a.mcpServers, MCPStatus{Name: sc.Name, Command: sc.Command, Tools: names, Info: client.ServerInfo().Name})
	}
	return nil
}

// MCPStatus describes one MCP server for `trellis mcp list`. Error is set when
// the server could not be started or did not list its tools.
type MCPStatus struct {
	Name    string   `json:"name"`
	Command string   `json:"command"`
	Tools   []string `json:"tools"`
	Info    string   `json:"info,omitempty"`
	Error   string   `json:"error,omitempty"`
}
