package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/verkstaddev/trellis/internal/mcp/mockserver"
)

// TestHelperProcess runs the mock MCP server when re-executed by the client
// tests (the standard helper-process pattern for subprocess tests).
func TestHelperProcess(t *testing.T) {
	mode := os.Getenv("GO_WANT_MOCK_MCP")
	if mode == "" {
		return
	}
	switch mode {
	case "1":
		if err := mockserver.Serve(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	case "exit":
		fmt.Fprintln(os.Stderr, "mock server crashed on startup")
		os.Exit(3)
	case "slow":
		time.Sleep(5 * time.Second)
		os.Exit(0)
	case "die":
		// Answer initialize, then exit so the next request sees EOF.
		buf := make([]byte, 4096)
		n, _ := os.Stdin.Read(buf)
		line := strings.TrimSpace(string(buf[:n]))
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal([]byte(line), &req)
		fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2024-11-05","serverInfo":{"name":"die-server","version":"0.1"}}}`+"\n", req.ID)
		os.Exit(0)
	default:
		os.Exit(2)
	}
}

func helperStart(t *testing.T, mode string) *Client {
	t.Helper()
	c, err := StartContext(context.Background(), os.Args[0], []string{"-test.run=^TestHelperProcess$"}, map[string]string{"GO_WANT_MOCK_MCP": mode})
	if err != nil {
		t.Fatalf("start helper (%s): %v", mode, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestClientHandshakeAndTools(t *testing.T) {
	c := helperStart(t, "1")
	if info := c.ServerInfo(); info.Name != "trellis-mock-mcp" || info.Version != "1.0.0" {
		t.Errorf("server info = %+v", info)
	}
	if c.PID() <= 0 {
		t.Errorf("PID = %d", c.PID())
	}
	tools, err := c.ListTools()
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 3 {
		t.Fatalf("tools = %+v", tools)
	}
	byName := map[string]Tool{}
	for _, tool := range tools {
		byName[tool.Name] = tool
	}
	if byName["echo"].Description == "" || len(byName["echo"].InputSchema) == 0 {
		t.Errorf("echo tool = %+v", byName["echo"])
	}
	var schema map[string]any
	if err := json.Unmarshal(byName["add"].InputSchema, &schema); err != nil || schema["type"] != "object" {
		t.Errorf("add schema = %s (%v)", byName["add"].InputSchema, err)
	}
	// Tool calls.
	out, err := c.CallTool("echo", json.RawMessage(`{"text":"hello"}`))
	if err != nil || out != "echo: hello" {
		t.Errorf("echo = %q, %v", out, err)
	}
	out, err = c.CallTool("add", json.RawMessage(`{"a":2,"b":3.5}`))
	if err != nil || out != "5.5" {
		t.Errorf("add = %q, %v", out, err)
	}
	if _, err := c.CallTool("fail", json.RawMessage(`{"message":"deliberate failure"}`)); err == nil || !strings.Contains(err.Error(), "deliberate failure") {
		t.Errorf("fail tool error = %v", err)
	}
	if _, err := c.CallTool("nope", json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "unknown tool") {
		t.Errorf("unknown tool error = %v", err)
	}
	// Empty or invalid arguments become {}.
	out, err = c.CallTool("echo", nil)
	if err != nil || out != "echo: " {
		t.Errorf("echo with nil args = %q, %v", out, err)
	}
	out, err = c.CallTool("echo", json.RawMessage(`{not json`))
	if err != nil || out != "echo: " {
		t.Errorf("echo with invalid args = %q, %v", out, err)
	}
	// Several calls in a row keep ids in sync.
	for i := 0; i < 5; i++ {
		want := fmt.Sprintf("echo: %d", i)
		if out, err := c.CallTool("echo", json.RawMessage(fmt.Sprintf(`{"text":"%d"}`, i))); err != nil || out != want {
			t.Fatalf("call %d = %q, %v", i, out, err)
		}
	}
	// Close is idempotent and later calls fail cleanly.
	if err := c.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
	if err := c.Close(); err != nil {
		t.Errorf("second Close = %v", err)
	}
	if _, err := c.ListTools(); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Errorf("call after close = %v", err)
	}
}

func TestStartErrors(t *testing.T) {
	if _, err := Start("", nil, nil); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("empty command error = %v", err)
	}
	if _, err := Start("/nonexistent/mcp-server-binary", nil, nil); err == nil {
		t.Error("missing binary should fail")
	}
	// A server that exits during startup surfaces stderr.
	_, err := Start(os.Args[0], []string{"-test.run=^TestHelperProcess$"}, map[string]string{"GO_WANT_MOCK_MCP": "exit"})
	if err == nil || !strings.Contains(err.Error(), "mock server crashed on startup") {
		t.Errorf("crashed server error = %v", err)
	}
	// A server that never answers times out during initialize.
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, err = StartContext(ctx, os.Args[0], []string{"-test.run=^TestHelperProcess$"}, map[string]string{"GO_WANT_MOCK_MCP": "slow"})
	if err == nil {
		t.Fatal("slow server should fail to initialize")
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("handshake timeout took %v", time.Since(start))
	}
	// A server that dies after initialize produces a clear error on the next call.
	c, err := Start(os.Args[0], []string{"-test.run=^TestHelperProcess$"}, map[string]string{"GO_WANT_MOCK_MCP": "die"})
	if err != nil {
		// Depending on timing the process may already be gone during initialize.
		if !strings.Contains(err.Error(), "exited") && !strings.Contains(err.Error(), "closed") {
			t.Fatalf("unexpected die error: %v", err)
		}
		return
	}
	defer c.Close()
	if c.ServerInfo().Name != "die-server" {
		t.Errorf("info = %+v", c.ServerInfo())
	}
	if _, err := c.ListTools(); err == nil || (!strings.Contains(err.Error(), "closed") && !strings.Contains(err.Error(), "exited")) {
		t.Errorf("call after server death = %v", err)
	}
}

func TestFormatResult(t *testing.T) {
	cases := []struct {
		name string
		res  CallResult
		want string
	}{
		{"single text", CallResult{Content: []Content{{Type: "text", Text: "hello"}}}, "hello"},
		{"multiple blocks", CallResult{Content: []Content{{Type: "text", Text: "a"}, {Type: "", Text: "b"}}}, "a\nb"},
		{"resource with text", CallResult{Content: []Content{{Type: "resource", Text: "doc"}}}, "doc"},
		{"image with mime", CallResult{Content: []Content{{Type: "image", MimeType: "image/png"}}}, "[image content: image/png]"},
		{"image without mime", CallResult{Content: []Content{{Type: "image"}}}, "[image content]"},
		{"empty text skipped", CallResult{Content: []Content{{Type: "text", Text: ""}}}, ""},
		{"structured fallback", CallResult{Structured: json.RawMessage(`{"ok":true}`)}, `{"ok":true}`},
		{"structured null ignored", CallResult{Structured: json.RawMessage(`null`)}, ""},
		{"text wins over structured", CallResult{Content: []Content{{Type: "text", Text: "t"}}, Structured: json.RawMessage(`{"x":1}`)}, "t"},
		{"empty", CallResult{}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatResult(tc.res); got != tc.want {
				t.Errorf("formatResult = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLimitedBuffer(t *testing.T) {
	b := &limitedBuffer{max: 5}
	n, err := b.Write([]byte("hello world"))
	if n != 11 || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if b.String() != "hello" {
		t.Errorf("String = %q", b.String())
	}
	b.Write([]byte("!"))
	if b.String() != "hello" {
		t.Errorf("overflow changed buffer: %q", b.String())
	}
}

func TestMockServerInProcess(t *testing.T) {
	requests := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"echo","arguments":{"text":"inproc"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"add","arguments":{"a":-1,"b":0.5}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"fail","arguments":{"message":"bad input"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"missing","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"echo","arguments":"oops"}}`,
		`{"jsonrpc":"2.0","id":9,"method":"unknown/method"}`,
		`not json at all`,
		``,
		`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"echo","arguments":{"text":"last"}}}`,
	}, "\n") + "\n"
	var out bytes.Buffer
	if err := mockserver.Serve(strings.NewReader(requests), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 11 {
		t.Fatalf("responses = %d, want 11:\n%s", len(lines), out.String())
	}
	// Line 0: initialize (notification produced no response).
	if !strings.Contains(lines[0], `"protocolVersion":"2024-11-05"`) || !strings.Contains(lines[0], `"id":1`) {
		t.Errorf("initialize response = %s", lines[0])
	}
	if !strings.Contains(lines[1], `"id":2`) || !strings.Contains(lines[1], `"result":{}`) {
		t.Errorf("ping response = %s", lines[1])
	}
	if !strings.Contains(lines[2], `"tools"`) || !strings.Contains(lines[2], `"echo"`) || !strings.Contains(lines[2], `"fail"`) {
		t.Errorf("tools/list response = %s", lines[2])
	}
	if !strings.Contains(lines[3], `"echo: inproc"`) || !strings.Contains(lines[3], `"isError":false`) {
		t.Errorf("echo response = %s", lines[3])
	}
	if !strings.Contains(lines[4], `"-0.5"`) {
		t.Errorf("add response = %s", lines[4])
	}
	if !strings.Contains(lines[5], `"isError":true`) || !strings.Contains(lines[5], `bad input`) {
		t.Errorf("fail response = %s", lines[5])
	}
	if !strings.Contains(lines[6], `-32602`) {
		t.Errorf("unknown tool response = %s", lines[6])
	}
	if !strings.Contains(lines[7], `-32602`) {
		t.Errorf("bad args response = %s", lines[7])
	}
	if !strings.Contains(lines[8], `-32601`) || !strings.Contains(lines[8], `unknown/method`) {
		t.Errorf("unknown method response = %s", lines[8])
	}
	if !strings.Contains(lines[9], `-32700`) {
		t.Errorf("parse error response = %s", lines[9])
	}
	// The final call after the empty line still worked (no response for the
	// notification or the blank line).
	if !strings.Contains(lines[10], `"id":10`) || !strings.Contains(lines[10], "echo: last") {
		t.Errorf("later call missing:\n%s", out.String())
	}
	tools := mockserver.Tools()
	if len(tools) != 3 {
		t.Errorf("Tools() = %d", len(tools))
	}
}
