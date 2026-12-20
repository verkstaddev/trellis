// Package provider contains the model providers: an OpenAI-compatible chat
// completions client and a deterministic mock used by tests, evals and demos.
package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/verkstaddev/trellis/internal/llm"
)

// OpenAI talks to any OpenAI-compatible /chat/completions endpoint.
type OpenAI struct {
	BaseURL string
	APIKey  string
	Client  *http.Client
}

// NewOpenAI builds a client. baseURL may include or omit the /v1 suffix and
// even the full /chat/completions path.
func NewOpenAI(baseURL, apiKey string) *OpenAI {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = "https://api.openai.com/v1"
	}
	return &OpenAI{
		BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey:  apiKey,
		Client:  &http.Client{Timeout: 0},
	}
}

// Name returns "openai".
func (o *OpenAI) Name() string { return "openai" }

func (o *OpenAI) endpoint() string {
	if strings.HasSuffix(o.BaseURL, "/chat/completions") {
		return o.BaseURL
	}
	return o.BaseURL + "/chat/completions"
}

func (o *OpenAI) httpClient() *http.Client {
	if o.Client != nil {
		return o.Client
	}
	return http.DefaultClient
}

type apiMessage struct {
	Role       string        `json:"role"`
	Content    string        `json:"content"`
	ToolCalls  []apiToolCall `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	Name       string        `json:"name,omitempty"`
}

type apiToolCall struct {
	ID       string          `json:"id"`
	Type     string          `json:"type"`
	Function apiFunctionCall `json:"function"`
}

type apiFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type apiTool struct {
	Type     string         `json:"type"`
	Function apiToolDefFunc `json:"function"`
}

type apiToolDefFunc struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type apiRequest struct {
	Model       string       `json:"model"`
	Messages    []apiMessage `json:"messages"`
	Tools       []apiTool    `json:"tools,omitempty"`
	ToolChoice  string       `json:"tool_choice,omitempty"`
	MaxTokens   int          `json:"max_tokens,omitempty"`
	Temperature *float64     `json:"temperature,omitempty"`
	Stream      bool         `json:"stream,omitempty"`
	StreamOpts  *streamOpts  `json:"stream_options,omitempty"`
}

type streamOpts struct {
	IncludeUsage bool `json:"include_usage"`
}

type apiResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message      apiRespMessage `json:"message"`
		Delta        apiRespMessage `json:"delta"`
		FinishReason string         `json:"finish_reason"`
	} `json:"choices"`
	Usage *llm.Usage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

type apiRespMessage struct {
	Role      string        `json:"role"`
	Content   string        `json:"content"`
	ToolCalls []apiToolCall `json:"tool_calls"`
}

func toAPIRequest(req llm.Request) apiRequest {
	out := apiRequest{
		Model:     req.Model,
		MaxTokens: req.MaxTokens,
		Stream:    req.Stream,
	}
	if req.Temperature != 0 {
		t := req.Temperature
		out.Temperature = &t
	}
	for _, m := range req.Messages {
		am := apiMessage{Role: string(m.Role), Content: m.Content, ToolCallID: m.ToolCallID, Name: m.Name}
		if m.Role == llm.RoleAssistant && len(m.ToolCalls) > 0 {
			for _, tc := range m.ToolCalls {
				am.ToolCalls = append(am.ToolCalls, apiToolCall{
					ID: tc.ID, Type: "function",
					Function: apiFunctionCall{Name: tc.Name, Arguments: tc.Arguments},
				})
			}
		}
		out.Messages = append(out.Messages, am)
	}
	for _, t := range req.Tools {
		params := t.Parameters
		if len(params) == 0 {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out.Tools = append(out.Tools, apiTool{Type: "function", Function: apiToolDefFunc{Name: t.Name, Description: t.Description, Parameters: params}})
	}
	if len(out.Tools) > 0 {
		out.ToolChoice = "auto"
	}
	if req.Stream {
		out.StreamOpts = &streamOpts{IncludeUsage: true}
	}
	return out
}

func fromAPIMessage(m apiRespMessage) llm.Message {
	out := llm.Message{Role: llm.Role(m.Role), Content: m.Content}
	if out.Role == "" {
		out.Role = llm.RoleAssistant
	}
	for _, tc := range m.ToolCalls {
		out.ToolCalls = append(out.ToolCalls, llm.ToolCall{ID: tc.ID, Name: tc.Function.Name, Arguments: tc.Function.Arguments})
	}
	return out
}

// Chat performs a non-streaming completion.
func (o *OpenAI) Chat(ctx context.Context, req llm.Request) (llm.Response, error) {
	req.Stream = false
	return o.do(ctx, req, nil)
}

// Stream performs a streaming completion and calls onDelta for each text
// fragment. Tool call fragments are assembled and returned at the end.
func (o *OpenAI) Stream(ctx context.Context, req llm.Request, onDelta func(llm.Delta)) (llm.Response, error) {
	req.Stream = true
	return o.do(ctx, req, onDelta)
}

func (o *OpenAI) do(ctx context.Context, req llm.Request, onDelta func(llm.Delta)) (llm.Response, error) {
	body, err := json.Marshal(toAPIRequest(req))
	if err != nil {
		return llm.Response{}, fmt.Errorf("encode request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, o.endpoint(), bytes.NewReader(body))
	if err != nil {
		return llm.Response{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	if o.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+o.APIKey)
	}
	resp, err := o.httpClient().Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return llm.Response{}, ctx.Err()
		}
		return llm.Response{}, fmt.Errorf("provider request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var apiErr apiResponse
		if json.Unmarshal(msg, &apiErr) == nil && apiErr.Error != nil && apiErr.Error.Message != "" {
			return llm.Response{}, fmt.Errorf("provider error %d: %s", resp.StatusCode, apiErr.Error.Message)
		}
		return llm.Response{}, fmt.Errorf("provider error %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	if onDelta == nil {
		return o.readJSON(resp.Body, req)
	}
	return o.readStream(resp.Body, req, onDelta)
}

func (o *OpenAI) readJSON(body io.Reader, req llm.Request) (llm.Response, error) {
	raw, err := io.ReadAll(io.LimitReader(body, 8<<20))
	if err != nil {
		return llm.Response{}, fmt.Errorf("read response: %w", err)
	}
	var ar apiResponse
	if err := json.Unmarshal(raw, &ar); err != nil {
		return llm.Response{}, fmt.Errorf("decode response: %w", err)
	}
	if ar.Error != nil {
		return llm.Response{}, fmt.Errorf("provider error: %s", ar.Error.Message)
	}
	if len(ar.Choices) == 0 {
		return llm.Response{}, errors.New("provider returned no choices")
	}
	res := llm.Response{Message: fromAPIMessage(ar.Choices[0].Message), FinishReason: ar.Choices[0].FinishReason, Model: ar.Model}
	if ar.Usage != nil {
		res.Usage = *ar.Usage
	}
	if res.Message.Role == "" {
		res.Message.Role = llm.RoleAssistant
	}
	if res.Model == "" {
		res.Model = req.Model
	}
	fillUsage(&res.Usage)
	return res, nil
}

func (o *OpenAI) readStream(body io.Reader, req llm.Request, onDelta func(llm.Delta)) (llm.Response, error) {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	var (
		content  strings.Builder
		toolAcc  = map[int]*llm.ToolCall{}
		order    []int
		finish   string
		model    string
		usage    llm.Usage
		doneSent bool
		events   int
	)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			break
		}
		events++
		var chunk apiResponse
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			return llm.Response{}, fmt.Errorf("decode stream chunk: %w", err)
		}
		if chunk.Error != nil {
			return llm.Response{}, fmt.Errorf("provider error: %s", chunk.Error.Message)
		}
		if chunk.Model != "" {
			model = chunk.Model
		}
		if chunk.Usage != nil {
			usage = *chunk.Usage
		}
		for _, ch := range chunk.Choices {
			if ch.FinishReason != "" {
				finish = ch.FinishReason
			}
			if ch.Delta.Content != "" {
				content.WriteString(ch.Delta.Content)
				onDelta(llm.Delta{Text: ch.Delta.Content})
			}
		}
		// Tool call deltas need indexes; decode the chunk a second time with
		// the streaming shape.
		if strings.Contains(payload, `"tool_calls"`) {
			var sc2 struct {
				Choices []struct {
					Delta struct {
						ToolCalls []struct {
							Index    int    `json:"index"`
							ID       string `json:"id"`
							Function struct {
								Name      string `json:"name"`
								Arguments string `json:"arguments"`
							} `json:"function"`
						} `json:"tool_calls"`
					} `json:"delta"`
				} `json:"choices"`
			}
			if err := json.Unmarshal([]byte(payload), &sc2); err != nil {
				return llm.Response{}, fmt.Errorf("decode tool call chunk: %w", err)
			}
			for _, ch := range sc2.Choices {
				for _, dtc := range ch.Delta.ToolCalls {
					acc := toolAcc[dtc.Index]
					if acc == nil {
						acc = &llm.ToolCall{}
						toolAcc[dtc.Index] = acc
						order = append(order, dtc.Index)
					}
					if dtc.ID != "" {
						acc.ID = dtc.ID
					}
					if dtc.Function.Name != "" {
						acc.Name += dtc.Function.Name
					}
					acc.Arguments += dtc.Function.Arguments
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return llm.Response{}, fmt.Errorf("read stream: %w", err)
	}
	if events == 0 {
		return llm.Response{}, errors.New("provider returned no stream data")
	}
	if !doneSent {
		onDelta(llm.Delta{Done: true})
	}
	res := llm.Response{Model: model, FinishReason: finish, Usage: usage}
	res.Message = llm.Message{Role: llm.RoleAssistant, Content: content.String()}
	for _, idx := range order {
		tc := toolAcc[idx]
		if tc.ID == "" {
			tc.ID = fmt.Sprintf("call_%d", idx+1)
		}
		res.Message.ToolCalls = append(res.Message.ToolCalls, *tc)
	}
	if res.Model == "" {
		res.Model = req.Model
	}
	fillUsage(&res.Usage)
	return res, nil
}

func fillUsage(u *llm.Usage) {
	if u.TotalTokens == 0 {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
}

// Ensure interface compliance.
var (
	_ llm.Provider          = (*OpenAI)(nil)
	_ llm.StreamingProvider = (*OpenAI)(nil)
)
