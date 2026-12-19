// Package mcp is a small Model Context Protocol client for stdio servers. It
// speaks newline-delimited JSON-RPC 2.0: initialize, tools/list and
// tools/call. Discovered tools are exposed to the Trellis agent loop.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// ProtocolVersion is the MCP revision this client asks for.
const ProtocolVersion = "2024-11-05"

// Tool is one tool advertised by an MCP server.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// Content is one content block in a tool result.
type Content struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Data     string `json:"data,omitempty"`
}

// ServerInfo is reported by the server during initialize.
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("mcp error %d: %s", e.Code, e.Message) }

// Client is a running stdio MCP server connection. Requests are serialized.
type Client struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader

	mu     sync.Mutex
	nextID int
	closed bool
	waitCh chan error
	stderr *limitedBuffer
	info   ServerInfo
}

type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < b.max {
		remain := b.max - b.buf.Len()
		if len(p) > remain {
			b.buf.Write(p[:remain])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Start launches a stdio MCP server, performs the initialize handshake and
// sends notifications/initialized. The server's stderr is captured (up to
// 16 KiB) for error messages.
func Start(command string, args []string, env map[string]string) (*Client, error) {
	if strings.TrimSpace(command) == "" {
		return nil, errors.New("mcp: command is empty")
	}
	return startProcess(context.Background(), command, args, env, nil)
}

// StartContext is Start with a context that bounds process startup and the
// initialize handshake. The returned client keeps running after ctx ends.
func StartContext(ctx context.Context, command string, args []string, env map[string]string) (*Client, error) {
	return startProcess(ctx, command, args, env, os.Environ())
}

func startProcess(ctx context.Context, command string, args []string, env map[string]string, baseEnv []string) (*Client, error) {
	cmd := exec.Command(command, args...)
	if baseEnv != nil || len(env) > 0 {
		cmdEnv := append([]string{}, baseEnv...)
		if baseEnv == nil {
			cmdEnv = os.Environ()
		}
		for k, v := range env {
			cmdEnv = append(cmdEnv, k+"="+v)
		}
		cmd.Env = cmdEnv
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp stdout pipe: %w", err)
	}
	errBuf := &limitedBuffer{max: 16 << 10}
	cmd.Stderr = errBuf
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("mcp start %s: %w", command, err)
	}
	c := &Client{
		cmd:    cmd,
		stdin:  stdin,
		stdout: bufio.NewReaderSize(stdout, 64<<10),
		waitCh: make(chan error, 1),
		stderr: errBuf,
	}
	go func() { c.waitCh <- cmd.Wait() }()

	initCtx := ctx
	if initCtx == nil {
		initCtx = context.Background()
	}
	var cancel context.CancelFunc
	if _, hasDeadline := initCtx.Deadline(); !hasDeadline {
		initCtx, cancel = context.WithTimeout(initCtx, 15*time.Second)
		defer cancel()
	}
	// The handshake is bounded by closing the process on timeout.
	done := make(chan struct{})
	go func() {
		select {
		case <-initCtx.Done():
			c.kill()
		case <-done:
		}
	}()
	initParams := map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "trellis", "version": "1.0.0"},
	}
	var result struct {
		ProtocolVersion string     `json:"protocolVersion"`
		ServerInfo      ServerInfo `json:"serverInfo"`
	}
	if err := c.callCtx(initCtx, "initialize", initParams, &result); err != nil {
		close(done)
		c.kill()
		return nil, fmt.Errorf("mcp initialize %s: %w%s", command, err, c.stderrSuffix())
	}
	c.info = result.ServerInfo
	// Notification: no id, no response expected.
	note, _ := json.Marshal(rpcRequest{JSONRPC: "2.0", Method: "notifications/initialized"})
	if _, err := c.stdin.Write(append(note, '\n')); err != nil {
		close(done)
		c.kill()
		return nil, fmt.Errorf("mcp initialized notification: %w", err)
	}
	close(done)
	return c, nil
}

func (c *Client) stderrSuffix() string {
	s := strings.TrimSpace(c.stderr.String())
	if s == "" {
		return ""
	}
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return " (stderr: " + s + ")"
}

// ServerInfo returns the name and version reported during initialize.
func (c *Client) ServerInfo() ServerInfo { return c.info }

// PID returns the server process id.
func (c *Client) PID() int {
	if c.cmd == nil || c.cmd.Process == nil {
		return 0
	}
	return c.cmd.Process.Pid
}

func (c *Client) kill() {
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
}

// defaultCallTimeout bounds one request when the caller passes a context
// with no deadline, so a stalled server cannot hang a turn forever.
const defaultCallTimeout = 60 * time.Second

func (c *Client) call(method string, params any, out any) error {
	return c.callCtx(context.Background(), method, params, out)
}

// callCtx sends one request and waits for its response. If ctx is cancelled
// or its deadline passes while waiting, the server process is killed and the
// client is marked closed: a single hung server cannot block the agent or
// other calls, and a fresh connection is needed for later calls.
func (c *Client) callCtx(ctx context.Context, method string, params any, out any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("mcp client is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, has := ctx.Deadline(); !has {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultCallTimeout)
		defer cancel()
	}
	c.nextID++
	id := c.nextID
	req, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return err
	}
	if _, err := c.stdin.Write(append(req, '\n')); err != nil {
		return fmt.Errorf("write request: %w%s", err, c.stderrSuffix())
	}
	type readResult struct {
		line []byte
		err  error
	}
	for {
		if cerr := ctx.Err(); cerr != nil {
			c.closed = true
			c.kill()
			return fmt.Errorf("mcp %s: %w", method, cerr)
		}
		ch := make(chan readResult, 1)
		go func() {
			line, rerr := c.stdout.ReadBytes('\n')
			ch <- readResult{line, rerr}
		}()
		var line []byte
		var err error
		select {
		case <-ctx.Done():
			c.closed = true
			c.kill()
			return fmt.Errorf("mcp %s: %w", method, ctx.Err())
		case res := <-ch:
			line, err = res.line, res.err
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				// Wait briefly so a crashing server's exit status and stderr
				// are reported instead of a generic closed-connection error.
				select {
				case werr := <-c.waitCh:
					if werr != nil {
						return fmt.Errorf("server exited: %v%s", werr, c.stderrSuffix())
					}
				case <-ctx.Done():
					return fmt.Errorf("mcp %s: %w", method, ctx.Err())
				case <-time.After(2 * time.Second):
				}
				return fmt.Errorf("server closed the connection%s", c.stderrSuffix())
			}
			return fmt.Errorf("read response: %w", err)
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var resp rpcResponse
		if err := json.Unmarshal(line, &resp); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
		// Skip notifications and server-to-client requests (no matching id).
		if len(resp.ID) == 0 || string(resp.ID) == "null" {
			continue
		}
		var gotID int
		if err := json.Unmarshal(resp.ID, &gotID); err != nil || gotID != id {
			continue
		}
		if resp.Error != nil {
			return resp.Error
		}
		if out != nil && len(resp.Result) > 0 {
			if err := json.Unmarshal(resp.Result, out); err != nil {
				return fmt.Errorf("decode result: %w", err)
			}
		}
		return nil
	}
}

// ListTools asks the server for its tools, following nextCursor pages up to a
// small cap.
func (c *Client) ListTools() ([]Tool, error) {
	var out []Tool
	cursor := ""
	for page := 0; page < 20; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var res struct {
			Tools      []Tool `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := c.call("tools/list", params, &res); err != nil {
			return nil, err
		}
		out = append(out, res.Tools...)
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	return out, nil
}

// CallResult is the decoded tools/call result.
type CallResult struct {
	Content    []Content       `json:"content"`
	IsError    bool            `json:"isError"`
	Structured json.RawMessage `json:"structuredContent,omitempty"`
}

// CallTool calls a tool and returns its text output. An MCP isError result is
// returned as a Go error carrying the server's message.
func (c *Client) CallTool(name string, args json.RawMessage) (string, error) {
	return c.CallToolContext(context.Background(), name, args)
}

// CallToolContext is CallTool with cancellation. When ctx is cancelled the
// server process is killed and the error wraps ctx.Err().
func (c *Client) CallToolContext(ctx context.Context, name string, args json.RawMessage) (string, error) {
	if !json.Valid(args) || len(args) == 0 {
		args = json.RawMessage("{}")
	}
	var rawArgs any
	if err := json.Unmarshal(args, &rawArgs); err != nil {
		return "", fmt.Errorf("invalid tool arguments: %w", err)
	}
	var res CallResult
	if err := c.callCtx(ctx, "tools/call", map[string]any{"name": name, "arguments": rawArgs}, &res); err != nil {
		return "", err
	}
	text := formatResult(res)
	if res.IsError {
		if text == "" {
			text = "tool reported an error"
		}
		return "", errors.New(text)
	}
	return text, nil
}

func formatResult(res CallResult) string {
	var parts []string
	for _, block := range res.Content {
		switch block.Type {
		case "text", "":
			if block.Text != "" {
				parts = append(parts, block.Text)
			}
		case "resource":
			if block.Text != "" {
				parts = append(parts, block.Text)
			}
		default:
			if block.Text != "" {
				parts = append(parts, block.Text)
			} else if block.MimeType != "" {
				parts = append(parts, fmt.Sprintf("[%s content: %s]", block.Type, block.MimeType))
			} else {
				parts = append(parts, fmt.Sprintf("[%s content]", block.Type))
			}
		}
	}
	if len(parts) == 0 && len(res.Structured) > 0 && string(res.Structured) != "null" {
		parts = append(parts, string(res.Structured))
	}
	return strings.Join(parts, "\n")
}

// Close stops the server: stdin is closed first for a clean shutdown, then the
// process is killed if it does not exit within a short grace period.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	_ = c.stdin.Close()
	c.mu.Unlock()
	select {
	case err := <-c.waitCh:
		return err
	case <-time.After(500 * time.Millisecond):
		c.kill()
		select {
		case <-c.waitCh:
		case <-time.After(2 * time.Second):
		}
		return nil
	}
}
