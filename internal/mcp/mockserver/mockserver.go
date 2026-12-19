// Package mockserver is a tiny stdio MCP server used by tests and shipped as
// cmd/mock-mcp. It implements the initialize handshake and three tools: echo,
// add and fail.
package mockserver

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
)

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Tool descriptions returned by tools/list.
func Tools() []map[string]any {
	return []map[string]any{
		{
			"name":        "echo",
			"description": "Echo the text back with a prefix.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"text": map[string]any{"type": "string", "description": "Text to echo."},
				},
				"required": []string{"text"},
			},
		},
		{
			"name":        "add",
			"description": "Add two numbers.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"a": map[string]any{"type": "number"},
					"b": map[string]any{"type": "number"},
				},
				"required": []string{"a", "b"},
			},
		},
		{
			"name":        "fail",
			"description": "Always returns an MCP tool error.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"message": map[string]any{"type": "string"},
				},
			},
		},
	}
}

// Serve reads JSON-RPC requests from in and writes responses to out until in
// reaches EOF.
func Serve(in io.Reader, out io.Writer) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), 8<<20)
	w := bufio.NewWriter(out)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req request
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			writeResp(w, response{JSONRPC: "2.0", Error: &rpcError{Code: -32700, Message: "parse error"}})
			continue
		}
		// Notifications have no id and expect no reply.
		isNotification := len(req.ID) == 0 || string(req.ID) == "null"
		if isNotification {
			continue
		}
		resp := handle(req)
		writeResp(w, resp)
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return w.Flush()
}

func writeResp(w *bufio.Writer, resp response) {
	raw, _ := json.Marshal(resp)
	_, _ = w.Write(append(raw, '\n'))
	_ = w.Flush()
}

func handle(req request) response {
	resp := response{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		resp.Result = map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "trellis-mock-mcp", "version": "1.0.0"},
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": Tools()}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			resp.Error = &rpcError{Code: -32602, Message: "invalid params"}
			return resp
		}
		result, rerr := call(p.Name, p.Arguments)
		if rerr != nil {
			resp.Error = rerr
			return resp
		}
		resp.Result = result
	default:
		resp.Error = &rpcError{Code: -32601, Message: "method not found: " + req.Method}
	}
	return resp
}

func call(name string, rawArgs json.RawMessage) (any, *rpcError) {
	textResult := func(text string, isErr bool) any {
		return map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}},
			"isError": isErr,
		}
	}
	switch name {
	case "echo":
		var a struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return nil, &rpcError{Code: -32602, Message: "invalid arguments for echo"}
		}
		return textResult("echo: "+a.Text, false), nil
	case "add":
		var a struct {
			A float64 `json:"a"`
			B float64 `json:"b"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return nil, &rpcError{Code: -32602, Message: "invalid arguments for add"}
		}
		sum := a.A + a.B
		out := strconv.FormatFloat(sum, 'f', -1, 64)
		return textResult(out, false), nil
	case "fail":
		var a struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(rawArgs, &a)
		msg := a.Message
		if msg == "" {
			msg = "requested failure"
		}
		return textResult(fmt.Sprintf("mock tool failure: %s", msg), true), nil
	default:
		return nil, &rpcError{Code: -32602, Message: "unknown tool: " + name}
	}
}
