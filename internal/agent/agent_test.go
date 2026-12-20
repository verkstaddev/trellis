package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/verkstaddev/trellis/internal/backend"
	"github.com/verkstaddev/trellis/internal/config"
	"github.com/verkstaddev/trellis/internal/llm"
	"github.com/verkstaddev/trellis/internal/memory"
	"github.com/verkstaddev/trellis/internal/provider"
	"github.com/verkstaddev/trellis/internal/security"
	"github.com/verkstaddev/trellis/internal/skills"
	"github.com/verkstaddev/trellis/internal/store"
	"github.com/verkstaddev/trellis/internal/tools"
)

type harness struct {
	t      *testing.T
	r      *Runner
	p      *provider.Mock
	st     *store.Store
	rt     *tools.Runtime
	skills *skills.Manager
	mem    *memory.Manager
	ws     string
	home   string
}

type harnessOpts struct {
	queue    []llm.Response
	learning config.LearningConfig
	memCfg   config.MemoryConfig
	maxSteps int
	maxDepth int
	maxKids  int
}

func newHarness(t *testing.T, ho harnessOpts) *harness {
	t.Helper()
	dir := t.TempDir()
	ws := filepath.Join(dir, "ws")
	home := filepath.Join(dir, "home")
	os.MkdirAll(ws, 0o755)
	os.MkdirAll(home, 0o755)
	sb, err := security.NewSandbox(ws, home)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := security.NewPolicy(security.ApprovalConfig{Default: security.ActionAllow})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sk := skills.New(filepath.Join(home, "skills"))
	mem := memory.New(st, home)
	rt := &tools.Runtime{
		Sandbox: sb, Policy: policy, Backend: &backend.Local{}, Memory: mem, Skills: sk, Store: st,
		AllowPrivateFetch: true,
	}
	reg := tools.Build(rt)
	if err := reg.RegisterFunc(llm.ToolSpec{
		Name: "probe", Description: "test tool", Parameters: json.RawMessage(`{"type":"object","properties":{"v":{"type":"string"}}}`),
	}, func(ctx context.Context, args json.RawMessage) (tools.Result, error) {
		return tools.Result{Output: "probe:" + string(args), Display: "probe"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	p := provider.NewMock()
	if len(ho.queue) > 0 {
		p.Enqueue(ho.queue...)
	}
	h := &harness{t: t, p: p, st: st, rt: rt, skills: sk, mem: mem, ws: ws, home: home}
	r, err := New(Options{
		Provider: p, Model: "test-model", MaxSteps: ho.maxSteps, Registry: reg, Runtime: rt, Store: st,
		Skills: sk, Memory: mem, Learning: ho.learning, MemoryCfg: ho.memCfg,
		MaxDepth: ho.maxDepth, MaxChildren: ho.maxKids,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.r = r
	return h
}

type eventLog struct {
	mu     sync.Mutex
	events []Event
}

func (l *eventLog) add(ev Event) {
	l.mu.Lock()
	l.events = append(l.events, ev)
	l.mu.Unlock()
}

func (l *eventLog) all() []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Event(nil), l.events...)
}

func (l *eventLog) count(typ EventType) int {
	n := 0
	for _, ev := range l.all() {
		if ev.Type == typ {
			n++
		}
	}
	return n
}

func (l *eventLog) first(typ EventType) (Event, bool) {
	for _, ev := range l.all() {
		if ev.Type == typ {
			return ev, true
		}
	}
	return Event{}, false
}

// infoContaining reports whether an info event contains substr.
func (l *eventLog) infoContaining(substr string) bool {
	for _, ev := range l.all() {
		if ev.Type == EventInfo && strings.Contains(ev.Text, substr) {
			return true
		}
	}
	return false
}

func (l *eventLog) textDeltas() string {
	var b strings.Builder
	for _, ev := range l.all() {
		if ev.Type == EventTextDelta {
			b.WriteString(ev.Text)
		}
	}
	return b.String()
}

const draftMarkdown = "---\nname: make-report\ndescription: Build a short report from notes\nkeywords: report, notes\nversion: 1\n---\n\n# Make report\n\n## Steps\n1. Read the notes.\n2. Write the report.\n"

func TestNewRunnerDefaults(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Error("missing provider should fail")
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := New(Options{Store: st}); err == nil {
		t.Error("missing provider should fail")
	}
	r, err := New(Options{Provider: provider.NewMock(), Store: st})
	if err != nil {
		t.Fatal(err)
	}
	if r.Model() != "mock-model" || r.ProviderName() != "mock" {
		t.Errorf("model/provider = %q/%q", r.Model(), r.ProviderName())
	}
	if r.maxSteps != 24 || r.maxTokens != 2048 || r.maxDepth != 2 || r.maxChildren != 6 {
		t.Errorf("defaults = steps %d tokens %d depth %d children %d", r.maxSteps, r.maxTokens, r.maxDepth, r.maxChildren)
	}
	if r.learning.MinSteps != 4 || r.memoryCfg.NudgeEvery != 8 {
		t.Errorf("learning/memory defaults = %+v / %+v", r.learning, r.memoryCfg)
	}
	if r.systemPrompt != DefaultSystemPrompt {
		t.Error("default system prompt not applied")
	}
	if r.Store() != st || r.Runtime() != nil || r.Registry() == nil {
		t.Error("accessors returned wrong values")
	}
	r.SetModel("other-model")
	if r.Model() != "other-model" {
		t.Errorf("SetModel = %q", r.Model())
	}
	r.SetModel("   ")
	if r.Model() != "other-model" {
		t.Error("blank SetModel should be ignored")
	}
	reg := tools.NewRegistry()
	r.SetRegistry(reg)
	r.SetRegistry(nil)
	if r.Registry() != reg {
		t.Error("SetRegistry(nil) should keep the registry")
	}
	r.SetClock(func() time.Time { return time.Unix(100, 0) })
	r.SetSummarizer(memory.ExtractiveSummarizer{})
}

func TestSimpleTurn(t *testing.T) {
	h := newHarness(t, harnessOpts{queue: []llm.Response{provider.Text("Hello there, friend.")}})
	var events eventLog
	res, err := h.r.RunTurn(context.Background(), "s1", "say hi", TurnOptions{OnEvent: events.add})
	if err != nil {
		t.Fatal(err)
	}
	if res.FinalText != "Hello there, friend." || res.Steps != 1 || res.ToolCalls != 0 {
		t.Errorf("result = %+v", res)
	}
	if res.Usage.TotalTokens == 0 {
		t.Error("usage was not accumulated")
	}
	if res.SessionID != "s1" {
		t.Errorf("session = %q", res.SessionID)
	}
	if events.count(EventStep) != 1 || events.count(EventText) != 1 {
		t.Errorf("events = %+v", events.all())
	}
	if got := events.textDeltas(); got != "Hello there, friend." {
		t.Errorf("streamed deltas = %q", got)
	}
	sess, err := h.st.GetSession("s1")
	if err != nil {
		t.Fatal(err)
	}
	if sess.Title != "say hi" || sess.Platform != "cli" || sess.Turns != 1 || sess.MessageCount != 2 {
		t.Errorf("session = %+v", sess)
	}
	msgs, _ := h.st.ListMessages("s1")
	if len(msgs) != 2 || msgs[0].Message.Role != llm.RoleUser || msgs[0].Message.Content != "say hi" || msgs[1].Message.Role != llm.RoleAssistant || msgs[1].Message.Content != "Hello there, friend." {
		t.Errorf("messages = %+v", msgs)
	}
	tot, _ := h.st.Totals()
	if tot.Calls != 1 || tot.TotalTokens != res.Usage.TotalTokens {
		t.Errorf("usage totals = %+v", tot)
	}
	reqs := h.p.Requests()
	if len(reqs) != 1 {
		t.Fatalf("provider calls = %d", len(reqs))
	}
	req := reqs[0]
	if req.Model != "test-model" || req.MaxTokens != 2048 || len(req.Messages) != 2 || req.Messages[0].Role != llm.RoleSystem {
		t.Errorf("request = %+v", req)
	}
	if !strings.Contains(req.Messages[0].Content, DefaultSystemPrompt) || !strings.Contains(req.Messages[0].Content, "Workspace root: "+h.ws) {
		t.Errorf("system prompt = %q", req.Messages[0].Content)
	}
	if len(req.Tools) == 0 {
		t.Error("request has no tools")
	}
	// Second turn keeps history and does not reset the title.
	h.p.Enqueue(provider.Text("Second answer"))
	res, err = h.r.RunTurn(context.Background(), "s1", "follow up question", TurnOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.FinalText != "Second answer" {
		t.Errorf("second result = %+v", res)
	}
	sess, _ = h.st.GetSession("s1")
	if sess.Title != "say hi" || sess.Turns != 2 || sess.MessageCount != 4 {
		t.Errorf("session after second turn = %+v", sess)
	}
	reqs = h.p.Requests()
	if len(reqs) != 2 || len(reqs[1].Messages) != 4 {
		t.Errorf("second request history = %+v", reqs[len(reqs)-1].Messages)
	}
}

func TestNonStreamingProviderPath(t *testing.T) {
	h := newHarness(t, harnessOpts{queue: []llm.Response{provider.Text("quiet answer")}})
	// Without OnEvent the runner uses Chat instead of Stream.
	res, err := h.r.RunTurn(context.Background(), "s1", "hello", TurnOptions{})
	if err != nil || res.FinalText != "quiet answer" {
		t.Fatalf("result = %+v, %v", res, err)
	}
	// A provider that is not a StreamingProvider also works.
	plain := &nonStreamProvider{resp: provider.Text("plain provider")}
	r, err := New(Options{Provider: plain, Store: h.st, Registry: h.r.Registry(), Runtime: h.rt})
	if err != nil {
		t.Fatal(err)
	}
	res, err = r.RunTurn(context.Background(), "s2", "hi", TurnOptions{OnEvent: func(Event) {}})
	if err != nil || res.FinalText != "plain provider" {
		t.Errorf("non-stream provider = %+v, %v", res, err)
	}
}

type nonStreamProvider struct{ resp llm.Response }

func (n *nonStreamProvider) Name() string { return "plain" }
func (n *nonStreamProvider) Chat(ctx context.Context, req llm.Request) (llm.Response, error) {
	return n.resp, nil
}

func TestEmptyInputAndDefaultSession(t *testing.T) {
	h := newHarness(t, harnessOpts{queue: []llm.Response{provider.Text("ok")}})
	if _, err := h.r.RunTurn(context.Background(), "s1", "   \n ", TurnOptions{}); err == nil {
		t.Fatal("empty input should fail")
	}
	if h.p.CallCount() != 0 {
		t.Error("provider was called for empty input")
	}
	res, err := h.r.RunTurn(context.Background(), "", "hello", TurnOptions{})
	if err != nil || res.SessionID != "default" {
		t.Fatalf("default session = %+v, %v", res, err)
	}
	if _, err := h.st.GetSession("default"); err != nil {
		t.Errorf("default session missing: %v", err)
	}
}

func TestToolLoopAndLogging(t *testing.T) {
	secretIn := `{"v":"key sk-abcdefghijklmnop1234"}`
	h := newHarness(t, harnessOpts{queue: []llm.Response{
		provider.ToolCall("probe", secretIn),
		provider.Text("finished the job"),
	}})
	// The probe tool returns a secret in its output so redaction can be checked.
	reg := h.r.Registry()
	reg.Unregister("probe")
	reg.RegisterFunc(llm.ToolSpec{Name: "probe", Description: "probe"}, func(ctx context.Context, args json.RawMessage) (tools.Result, error) {
		return tools.Result{Output: "token ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ok", Display: "probe"}, nil
	})
	var events eventLog
	res, err := h.r.RunTurn(context.Background(), "s1", "use the probe", TurnOptions{OnEvent: events.add})
	if err != nil {
		t.Fatal(err)
	}
	if res.FinalText != "finished the job" || res.Steps != 2 || res.ToolCalls != 1 {
		t.Errorf("result = %+v", res)
	}
	msgs, _ := h.st.ListMessages("s1")
	// user, assistant(tool call), tool result, assistant(final)
	if len(msgs) != 4 {
		t.Fatalf("messages = %d: %+v", len(msgs), msgs)
	}
	if len(msgs[1].Message.ToolCalls) != 1 || msgs[1].Message.ToolCalls[0].Name != "probe" {
		t.Errorf("assistant tool call message = %+v", msgs[1].Message)
	}
	toolMsg := msgs[2].Message
	if toolMsg.Role != llm.RoleTool || toolMsg.ToolCallID != "call_1_1" || toolMsg.Name != "probe" || !strings.Contains(toolMsg.Content, "token [REDACTED] ok") || strings.Contains(toolMsg.Content, "ghp_") {
		t.Errorf("stored tool result message should be redacted, got %+v", toolMsg)
	}
	if events.count(EventStep) != 2 || events.count(EventToolStart) != 1 || events.count(EventToolEnd) != 1 || events.count(EventText) != 1 {
		t.Errorf("event counts = %+v", events.all())
	}
	start, _ := events.first(EventToolStart)
	end, _ := events.first(EventToolEnd)
	if start.Tool != "probe" || start.Step != 1 || end.Tool != "probe" || end.IsError || end.Step != 1 {
		t.Errorf("tool events = %+v / %+v", start, end)
	}
	if strings.Contains(start.Args, "sk-abcdefghijklmnop1234") || strings.Contains(end.Output, "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ") {
		t.Errorf("secrets leaked into events: %+v %+v", start, end)
	}
	// Logged tool calls are redacted too.
	calls, err := h.st.ListToolCalls("s1", 10)
	if err != nil || len(calls) != 1 {
		t.Fatalf("tool calls = %+v, %v", calls, err)
	}
	rec := calls[0]
	if rec.Name != "probe" || rec.Step != 1 || rec.IsError {
		t.Errorf("tool call record = %+v", rec)
	}
	if strings.Contains(rec.Input, "sk-abcdefghijklmnop1234") || !strings.Contains(rec.Input, "[REDACTED]") {
		t.Errorf("input not redacted: %q", rec.Input)
	}
	if strings.Contains(rec.Output, "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ") || !strings.Contains(rec.Output, "[REDACTED]") {
		t.Errorf("output not redacted: %q", rec.Output)
	}
	// The second provider request carries the tool result.
	reqs := h.p.Requests()
	if len(reqs) != 2 {
		t.Fatalf("provider calls = %d", len(reqs))
	}
	last := reqs[1].Messages[len(reqs[1].Messages)-1]
	if last.Role != llm.RoleTool || last.ToolCallID != "call_1_1" || !strings.Contains(last.Content, "token ghp_") {
		t.Errorf("tool message sent to provider = %+v", last)
	}
}

func TestUnknownToolAndBadArguments(t *testing.T) {
	h := newHarness(t, harnessOpts{queue: []llm.Response{
		provider.ToolCalls(
			llm.ToolCall{Name: "does_not_exist", Arguments: "{}"},
			llm.ToolCall{Name: "probe", Arguments: "{not json"},
			llm.ToolCall{Name: "probe", Arguments: ""},
		),
		provider.Text("recovered"),
	}})
	var events eventLog
	res, err := h.r.RunTurn(context.Background(), "s1", "break things", TurnOptions{OnEvent: events.add})
	if err != nil {
		t.Fatal(err)
	}
	if res.FinalText != "recovered" || res.ToolCalls != 3 {
		t.Errorf("result = %+v", res)
	}
	calls, _ := h.st.ListToolCalls("s1", 10)
	if len(calls) != 3 {
		t.Fatalf("tool calls = %+v", calls)
	}
	if !calls[0].IsError || !strings.Contains(calls[0].Output, "unknown tool") {
		t.Errorf("unknown tool record = %+v", calls[0])
	}
	if !calls[1].IsError || !strings.Contains(calls[1].Output, "valid JSON") {
		t.Errorf("bad args record = %+v", calls[1])
	}
	if calls[2].IsError || calls[2].Input != "{}" || calls[2].Output != "probe:{}" {
		t.Errorf("empty args record = %+v", calls[2])
	}
	if events.count(EventToolEnd) != 3 {
		t.Errorf("tool end events = %d", events.count(EventToolEnd))
	}
}

type failingTool struct{ name string }

func (f failingTool) Spec() llm.ToolSpec { return llm.ToolSpec{Name: f.name, Description: "fails"} }
func (f failingTool) Run(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	return tools.Result{}, errors.New("tool exploded")
}

func TestToolErrorResult(t *testing.T) {
	h := newHarness(t, harnessOpts{queue: []llm.Response{provider.ToolCall("boom", "{}"), provider.Text("handled")}})
	if err := h.r.Registry().Register(failingTool{name: "boom"}); err != nil {
		t.Fatal(err)
	}
	res, err := h.r.RunTurn(context.Background(), "s1", "x", TurnOptions{})
	if err != nil || res.FinalText != "handled" {
		t.Fatalf("result = %+v, %v", res, err)
	}
	msgs, _ := h.st.ListMessages("s1")
	if !strings.Contains(msgs[2].Message.Content, "Error: tool exploded") {
		t.Errorf("tool error message = %q", msgs[2].Message.Content)
	}
	calls, _ := h.st.ListToolCalls("s1", 10)
	if len(calls) != 1 || !calls[0].IsError {
		t.Errorf("error not logged: %+v", calls)
	}
}

func TestParallelToolExecution(t *testing.T) {
	h := newHarness(t, harnessOpts{queue: []llm.Response{
		provider.ToolCalls(
			llm.ToolCall{Name: "slow_a", Arguments: `{"v":"a"}`},
			llm.ToolCall{Name: "slow_b", Arguments: `{"v":"b"}`},
		),
		provider.Text("both done"),
	}})
	aStarted := make(chan struct{})
	bStarted := make(chan struct{})
	reg := h.r.Registry()
	reg.RegisterFunc(llm.ToolSpec{Name: "slow_a", Description: "a"}, func(ctx context.Context, args json.RawMessage) (tools.Result, error) {
		close(aStarted)
		// Would deadlock if the tools ran sequentially.
		select {
		case <-bStarted:
		case <-time.After(3 * time.Second):
			return tools.Result{}, errors.New("slow_a timed out waiting for slow_b; tools are not parallel")
		}
		return tools.Result{Output: "A"}, nil
	})
	reg.RegisterFunc(llm.ToolSpec{Name: "slow_b", Description: "b"}, func(ctx context.Context, args json.RawMessage) (tools.Result, error) {
		close(bStarted)
		select {
		case <-aStarted:
		case <-time.After(3 * time.Second):
			return tools.Result{}, errors.New("slow_b timed out waiting for slow_a")
		}
		return tools.Result{Output: "B"}, nil
	})
	res, err := h.r.RunTurn(context.Background(), "s1", "run both", TurnOptions{})
	if err != nil || res.FinalText != "both done" || res.ToolCalls != 2 {
		t.Fatalf("result = %+v, %v", res, err)
	}
	msgs, _ := h.st.ListMessages("s1")
	if msgs[2].Message.Content != "A" || msgs[3].Message.Content != "B" {
		t.Errorf("results out of order: %q, %q", msgs[2].Message.Content, msgs[3].Message.Content)
	}
}

func TestStepLimit(t *testing.T) {
	h := newHarness(t, harnessOpts{maxSteps: 3})
	for i := 0; i < 3; i++ {
		h.p.Enqueue(provider.ToolCall("probe", "{}"))
	}
	var events eventLog
	res, err := h.r.RunTurn(context.Background(), "s1", "loop forever", TurnOptions{OnEvent: events.add})
	if !errors.Is(err, ErrStepLimit) {
		t.Fatalf("err = %v, want ErrStepLimit", err)
	}
	if res.Steps != 3 || res.ToolCalls != 3 || res.FinalText != "" {
		t.Errorf("result = %+v", res)
	}
	if h.p.CallCount() != 3 {
		t.Errorf("provider calls = %d, want 3", h.p.CallCount())
	}
	if errEv, ok := events.first(EventError); !ok || !errors.Is(errEv.Err, ErrStepLimit) {
		t.Errorf("error event = %+v", errEv)
	}
	// The next turn starts fresh and still works.
	h.p.Enqueue(provider.Text("out of the loop"))
	res, err = h.r.RunTurn(context.Background(), "s1", "new task", TurnOptions{})
	if err != nil || res.FinalText != "out of the loop" {
		t.Errorf("recovery turn = %+v, %v", res, err)
	}
}

func TestProviderError(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	h.p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) {
		if call == 1 {
			return llm.Response{}, errors.New("upstream is down")
		}
		return provider.Text("second try"), nil
	})
	res, err := h.r.RunTurn(context.Background(), "s1", "hello", TurnOptions{})
	if err == nil || !strings.Contains(err.Error(), "upstream is down") || !strings.Contains(err.Error(), "provider") {
		t.Fatalf("error = %v", err)
	}
	if res == nil || res.FinalText != "" || res.Steps != 1 {
		t.Errorf("result = %+v", res)
	}
	// The user message was saved, the next turn works.
	msgs, _ := h.st.ListMessages("s1")
	if len(msgs) != 1 || msgs[0].Message.Role != llm.RoleUser {
		t.Errorf("messages after failure = %+v", msgs)
	}
	res, err = h.r.RunTurn(context.Background(), "s1", "again", TurnOptions{})
	if err != nil || res.FinalText != "second try" {
		t.Errorf("retry = %+v, %v", res, err)
	}
}

func TestCancellation(t *testing.T) {
	t.Run("context cancelled before the turn", func(t *testing.T) {
		h := newHarness(t, harnessOpts{queue: []llm.Response{provider.Text("never")}})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := h.r.RunTurn(ctx, "s1", "hello", TurnOptions{})
		if !errors.Is(err, ErrInterrupted) {
			t.Fatalf("err = %v, want ErrInterrupted", err)
		}
		if h.p.CallCount() != 0 {
			t.Error("provider was called after cancellation")
		}
	})
	t.Run("cancelled while waiting for the provider", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		h.p.HangOnCall(1)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(40 * time.Millisecond)
			cancel()
		}()
		start := time.Now()
		_, err := h.r.RunTurn(ctx, "s1", "hello", TurnOptions{})
		if !errors.Is(err, ErrInterrupted) {
			t.Fatalf("err = %v, want ErrInterrupted", err)
		}
		if time.Since(start) > 3*time.Second {
			t.Fatal("cancel took too long")
		}
	})
	t.Run("cancelled during tool execution", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		h.p.Enqueue(
			provider.ToolCall("block_on_ctx", "{}"),
			provider.Text("never reached"),
		)
		h.r.Registry().RegisterFunc(llm.ToolSpec{Name: "block_on_ctx", Description: "blocks"}, func(ctx context.Context, args json.RawMessage) (tools.Result, error) {
			<-ctx.Done()
			return tools.Result{}, ctx.Err()
		})
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(40 * time.Millisecond)
			cancel()
		}()
		_, err := h.r.RunTurn(ctx, "s1", "run blocking tool", TurnOptions{})
		if !errors.Is(err, ErrInterrupted) {
			t.Fatalf("err = %v, want ErrInterrupted", err)
		}
		if h.p.CallCount() != 1 {
			t.Errorf("provider calls = %d, want 1", h.p.CallCount())
		}
		// The tool message is still recorded for the interrupted call.
		msgs, _ := h.st.ListMessages("s1")
		found := false
		for _, m := range msgs {
			if m.Message.Role == llm.RoleTool {
				found = true
			}
		}
		if !found {
			t.Error("interrupted tool result was not recorded")
		}
	})
}

func TestRedirect(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	firstStarted := make(chan struct{})
	var calls int
	var mu sync.Mutex
	h.p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			close(firstStarted)
			<-reqCtxDone(req)
			return llm.Response{}, context.Canceled
		}
		return provider.Text("steered answer"), nil
	})
	redirect := make(chan string, 1)
	go func() {
		<-firstStarted
		redirect <- "actually do something else"
	}()
	var events eventLog
	res, err := h.r.RunTurn(context.Background(), "s1", "original task", TurnOptions{OnEvent: events.add, Redirect: redirect})
	if err != nil {
		t.Fatalf("turn failed: %v", err)
	}
	if res.FinalText != "steered answer" {
		t.Errorf("final = %q", res.FinalText)
	}
	info, ok := events.first(EventInfo)
	if !ok || !strings.Contains(info.Text, "Redirected: actually do something else") {
		t.Errorf("redirect info event = %+v", info)
	}
	msgs, _ := h.st.ListMessages("s1")
	var userMsgs []string
	for _, m := range msgs {
		if m.Message.Role == llm.RoleUser {
			userMsgs = append(userMsgs, m.Message.Content)
		}
	}
	if len(userMsgs) != 2 || userMsgs[0] != "original task" || userMsgs[1] != "actually do something else" {
		t.Errorf("user messages = %v", userMsgs)
	}
	reqs := h.p.Requests()
	if len(reqs) < 2 {
		t.Fatalf("provider calls = %d", len(reqs))
	}
	lastReq := reqs[len(reqs)-1]
	if lastReq.Messages[1].Content != "original task" || lastReq.Messages[len(lastReq.Messages)-1].Content != "actually do something else" {
		t.Errorf("second request messages = %+v", lastReq.Messages)
	}
}

// reqCtxDone is a helper that waits on the context carried by a request. The
// mock passes the request only, so redirect tests instead cancel by using the
// provider's own context via a hook. This indirection keeps the hook simple.
func reqCtxDone(req llm.Request) <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		// The hook has no ctx, so close shortly after the provider starts to
		// avoid hanging the test; the redirect arrives at the same moment.
		time.Sleep(200 * time.Millisecond)
		close(ch)
	}()
	return ch
}

func TestRedirectDuringToolStep(t *testing.T) {
	// A redirect that arrives while the model streams a final answer discards
	// that answer and asks the model again with the new message.
	h := newHarness(t, harnessOpts{})
	redirect := make(chan string, 1)
	var n int
	var mu sync.Mutex
	h.p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) {
		mu.Lock()
		n++
		cur := n
		mu.Unlock()
		if cur == 1 {
			redirect <- "new direction"
			// Give the redirect goroutine time to cancel this step; the
			// hook has no access to the step context.
			time.Sleep(120 * time.Millisecond)
			return provider.Text("discarded answer"), nil
		}
		return provider.Text("final after redirect"), nil
	})
	var events eventLog
	res, err := h.r.RunTurn(context.Background(), "s1", "start", TurnOptions{OnEvent: events.add, Redirect: redirect})
	if err != nil {
		t.Fatal(err)
	}
	if res.FinalText != "final after redirect" {
		t.Errorf("final = %q", res.FinalText)
	}
	// The discarded answer is not stored as an assistant message.
	msgs, _ := h.st.ListMessages("s1")
	for _, m := range msgs {
		if strings.Contains(m.Message.Content, "discarded answer") {
			t.Errorf("discarded answer was stored: %+v", msgs)
		}
	}
	if info, ok := events.first(EventInfo); !ok || !strings.Contains(info.Text, "new direction") {
		t.Errorf("redirect event = %+v", info)
	}
}

func TestLearningDrafting(t *testing.T) {
	t.Run("draft after enough tool calls", func(t *testing.T) {
		h := newHarness(t, harnessOpts{
			queue: []llm.Response{
				provider.ToolCall("probe", `{"v":"1"}`),
				provider.ToolCall("probe", `{"v":"2"}`),
				provider.Text("all done"),
				provider.Text(draftMarkdown),
			},
			learning: config.LearningConfig{Enabled: true, MinSteps: 2, AutoAccept: false},
		})
		var events eventLog
		res, err := h.r.RunTurn(context.Background(), "s1", "make a report from the notes", TurnOptions{OnEvent: events.add})
		if err != nil {
			t.Fatal(err)
		}
		if res.DraftedSkill == nil {
			t.Fatal("no skill drafted")
		}
		sk := res.DraftedSkill
		if sk.Name != "make-report" || sk.Version != 1 || !strings.Contains(sk.Reason, "2 tool calls") || len(sk.Keywords) != 2 {
			t.Errorf("drafted = %+v", sk)
		}
		if _, err := h.skills.Get("make-report"); err == nil {
			t.Error("draft should not be live before accept")
		}
		if _, err := h.skills.GetDraft("make-report"); err != nil {
			t.Errorf("draft file missing: %v", err)
		}
		ev, ok := events.first(EventSkillDraft)
		if !ok || ev.Draft == nil || ev.Draft.Name != "make-report" {
			t.Errorf("skill draft event = %+v", ev)
		}
		reqs := h.p.Requests()
		if len(reqs) != 4 {
			t.Fatalf("provider calls = %d, want 4", len(reqs))
		}
		draftReq := reqs[3]
		if !strings.Contains(draftReq.Messages[0].Content, provider.SkillDraftMarker) {
			t.Errorf("draft request missing marker: %q", draftReq.Messages[0].Content)
		}
		if !strings.Contains(draftReq.Messages[1].Content, "Original task:\nmake a report from the notes") || !strings.Contains(draftReq.Messages[1].Content, "TOOL CALL: probe") {
			t.Errorf("draft input = %q", draftReq.Messages[1].Content)
		}
	})
	t.Run("no draft below threshold", func(t *testing.T) {
		h := newHarness(t, harnessOpts{
			queue:    []llm.Response{provider.ToolCall("probe", "{}"), provider.Text("done")},
			learning: config.LearningConfig{Enabled: true, MinSteps: 4},
		})
		res, err := h.r.RunTurn(context.Background(), "s1", "simple task", TurnOptions{})
		if err != nil || res.DraftedSkill != nil {
			t.Fatalf("result = %+v, %v", res, err)
		}
		if h.p.CallCount() != 2 {
			t.Errorf("provider calls = %d, want 2 (no draft call)", h.p.CallCount())
		}
	})
	t.Run("force learn with no tools", func(t *testing.T) {
		h := newHarness(t, harnessOpts{
			queue:    []llm.Response{provider.Text("quick answer"), provider.Text(draftMarkdown)},
			learning: config.LearningConfig{Enabled: true, MinSteps: 4},
		})
		res, err := h.r.RunTurn(context.Background(), "s1", "explain the build", TurnOptions{ForceLearn: true})
		if err != nil || res.DraftedSkill == nil || h.p.CallCount() != 2 {
			t.Fatalf("force learn = %+v, %v (calls %d)", res, err, h.p.CallCount())
		}
		if !strings.Contains(res.DraftedSkill.Reason, "0 tool calls") {
			t.Errorf("reason = %q", res.DraftedSkill.Reason)
		}
	})
	t.Run("disabled learning and disable option", func(t *testing.T) {
		h := newHarness(t, harnessOpts{queue: []llm.Response{provider.Text("answer")}, learning: config.LearningConfig{Enabled: false}})
		res, err := h.r.RunTurn(context.Background(), "s1", "x", TurnOptions{ForceLearn: true})
		if err != nil || res.DraftedSkill != nil || h.p.CallCount() != 1 {
			t.Errorf("disabled learning = %+v, %v calls=%d", res, err, h.p.CallCount())
		}
		h2 := newHarness(t, harnessOpts{queue: []llm.Response{provider.Text("answer")}, learning: config.LearningConfig{Enabled: true, MinSteps: 1}})
		res, err = h2.r.RunTurn(context.Background(), "s1", "x", TurnOptions{ForceLearn: true, DisableLearn: true})
		if err != nil || res.DraftedSkill != nil || h2.p.CallCount() != 1 {
			t.Errorf("DisableLearn ignored = %+v, %v calls=%d", res, err, h2.p.CallCount())
		}
	})
	t.Run("auto accept saves live skill", func(t *testing.T) {
		h := newHarness(t, harnessOpts{
			queue:    []llm.Response{provider.Text("done"), provider.Text(draftMarkdown)},
			learning: config.LearningConfig{Enabled: true, MinSteps: 1, AutoAccept: true},
		})
		res, err := h.r.RunTurn(context.Background(), "s1", "make a report", TurnOptions{ForceLearn: true})
		if err != nil || res.DraftedSkill == nil {
			t.Fatalf("result = %+v, %v", res, err)
		}
		live, err := h.skills.Get("make-report")
		if err != nil || live.Version != 1 {
			t.Fatalf("auto accepted skill = %+v, %v", live, err)
		}
		if _, err := h.skills.GetDraft("make-report"); err == nil {
			t.Error("auto accepted skill should not remain a draft")
		}
	})
	t.Run("NONE creates nothing", func(t *testing.T) {
		h := newHarness(t, harnessOpts{
			queue:    []llm.Response{provider.Text("done"), provider.Text("NONE")},
			learning: config.LearningConfig{Enabled: true, MinSteps: 1},
		})
		var events eventLog
		res, err := h.r.RunTurn(context.Background(), "s1", "too routine", TurnOptions{ForceLearn: true, OnEvent: events.add})
		if err != nil || res.DraftedSkill != nil {
			t.Fatalf("result = %+v, %v", res, err)
		}
		if events.count(EventSkillDraft) != 0 || events.count(EventInfo) != 0 {
			t.Errorf("unexpected events: %+v", events.all())
		}
		if drafts, _ := h.skills.Drafts(); len(drafts) != 0 {
			t.Errorf("drafts = %+v", drafts)
		}
	})
	t.Run("invalid draft is skipped with info", func(t *testing.T) {
		h := newHarness(t, harnessOpts{
			queue:    []llm.Response{provider.Text("done"), provider.Text("---\nname: bad-draft\ndescription: x\n---\n")},
			learning: config.LearningConfig{Enabled: true, MinSteps: 1},
		})
		var events eventLog
		res, err := h.r.RunTurn(context.Background(), "s1", "x", TurnOptions{ForceLearn: true, OnEvent: events.add})
		if err != nil || res.DraftedSkill != nil {
			t.Fatalf("result = %+v, %v", res, err)
		}
		if info, ok := events.first(EventInfo); !ok || !strings.Contains(info.Text, "skill draft skipped") {
			t.Errorf("info event = %+v", info)
		}
	})
	t.Run("draft call failure is reported", func(t *testing.T) {
		h := newHarness(t, harnessOpts{learning: config.LearningConfig{Enabled: true, MinSteps: 1}})
		var calls int
		var mu sync.Mutex
		h.p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			if n == 1 {
				return provider.Text("answer"), nil
			}
			return llm.Response{}, errors.New("draft endpoint offline")
		})
		var events eventLog
		res, err := h.r.RunTurn(context.Background(), "s1", "task", TurnOptions{ForceLearn: true, OnEvent: events.add})
		if err != nil || res.DraftedSkill != nil {
			t.Fatalf("result = %+v, %v", res, err)
		}
		if info, ok := events.first(EventInfo); !ok || !strings.Contains(info.Text, "draft endpoint offline") {
			t.Errorf("info event = %+v", info)
		}
	})
	t.Run("keywords are derived when missing and fenced output is accepted", func(t *testing.T) {
		md := "Here is your skill:\n```markdown\n---\nname: Tidy The Changelog\ndescription: Tidy a changelog\nversion: 1\n---\n\n# Tidy\n1. Read the changelog.\n```\n"
		h := newHarness(t, harnessOpts{
			queue:    []llm.Response{provider.Text("done"), provider.Text(md)},
			learning: config.LearningConfig{Enabled: true, MinSteps: 1},
		})
		res, err := h.r.RunTurn(context.Background(), "s1", "tidy the changelog before release", TurnOptions{ForceLearn: true})
		if err != nil || res.DraftedSkill == nil {
			t.Fatalf("result = %+v, %v", res, err)
		}
		if res.DraftedSkill.Name != "tidy-the-changelog" {
			t.Errorf("normalized name = %q", res.DraftedSkill.Name)
		}
		if len(res.DraftedSkill.Keywords) == 0 {
			t.Error("keywords should be derived from the task")
		}
	})
	t.Run("existing draft is updated in place", func(t *testing.T) {
		h := newHarness(t, harnessOpts{
			queue: []llm.Response{
				provider.Text("first"), provider.Text(draftMarkdown),
				provider.Text("second"), provider.Text(strings.Replace(draftMarkdown, "2. Write the report.", "2. Write the report and send it.", 1)),
			},
			learning: config.LearningConfig{Enabled: true, MinSteps: 1},
		})
		if _, err := h.r.RunTurn(context.Background(), "s1", "make a report", TurnOptions{ForceLearn: true}); err != nil {
			t.Fatal(err)
		}
		res, err := h.r.RunTurn(context.Background(), "s1", "make a report again", TurnOptions{ForceLearn: true})
		if err != nil || res.DraftedSkill == nil {
			t.Fatalf("second draft = %+v, %v", res, err)
		}
		d, err := h.skills.GetDraft("make-report")
		if err != nil || !strings.Contains(d.Body, "send it") {
			t.Errorf("draft not updated in place: %+v, %v", d, err)
		}
		if drafts, _ := h.skills.Drafts(); len(drafts) != 1 {
			t.Errorf("expected one draft, got %d", len(drafts))
		}
	})
}

func TestSkillMatchingAndReuse(t *testing.T) {
	h := newHarness(t, harnessOpts{
		queue:    []llm.Response{provider.Text("deployed"), provider.Text("just chatting")},
		learning: config.LearningConfig{Enabled: false},
	})
	_, err := h.skills.Save(skills.Skill{Name: "deploy-site", Description: "Deploy the site", Keywords: []string{"deploy", "preview"}, Body: "# Steps\n1. Run make deploy."}, "")
	if err != nil {
		t.Fatal(err)
	}
	var events eventLog
	res, err := h.r.RunTurn(context.Background(), "s1", "please deploy the site", TurnOptions{OnEvent: events.add})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.SkillsUsed) != 1 || res.SkillsUsed[0] != "deploy-site" {
		t.Errorf("SkillsUsed = %v", res.SkillsUsed)
	}
	if info, ok := events.first(EventInfo); !ok || info.Text != "Using skill: deploy-site" {
		t.Errorf("skill info event = %+v", info)
	}
	reqs := h.p.Requests()
	sys := reqs[0].Messages[0].Content
	if !strings.Contains(sys, "### Skill: deploy-site (v1)") || !strings.Contains(sys, "Run make deploy.") {
		t.Errorf("skill block missing from system prompt:\n%s", sys)
	}
	outcomes, _ := h.st.SkillUsageOutcomes()
	if outcomes["deploy-site"]["used"] != 1 {
		t.Errorf("skill usage outcomes = %+v", outcomes)
	}
	if v, _ := h.st.GetKV("last_skills:s1"); v != "deploy-site" {
		t.Errorf("last_skills = %q", v)
	}
	// Second turn unrelated: no skill used, last_skills cleared.
	res, err = h.r.RunTurn(context.Background(), "s1", "just chatting about the weather", TurnOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.SkillsUsed) != 0 {
		t.Errorf("unrelated turn used skills: %v", res.SkillsUsed)
	}
	if v, _ := h.st.GetKV("last_skills:s1"); v != "" {
		t.Errorf("last_skills should be cleared, got %q", v)
	}
	reqs = h.p.Requests()
	if strings.Contains(reqs[1].Messages[0].Content, "### Skill: deploy-site") {
		t.Error("unmatched skill body leaked into system prompt")
	}
}

func TestCorrectionUpdatesSkill(t *testing.T) {
	h := newHarness(t, harnessOpts{
		queue: []llm.Response{
			provider.Text("deployed the old way"),
			provider.Text("done, using preview"),
		},
		learning: config.LearningConfig{Enabled: true, MinSteps: 4},
	})
	_, err := h.skills.Save(skills.Skill{Name: "deploy-site", Description: "Deploy the site", Keywords: []string{"deploy"}, Body: "# Steps\n1. Run make deploy."}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.r.RunTurn(context.Background(), "s1", "deploy the site", TurnOptions{}); err != nil {
		t.Fatal(err)
	}
	var events eventLog
	if _, err := h.r.RunTurn(context.Background(), "s1", "no, use make preview instead", TurnOptions{OnEvent: events.add}); err != nil {
		t.Fatal(err)
	}
	sk, err := h.skills.Get("deploy-site")
	if err != nil {
		t.Fatal(err)
	}
	if sk.Version != 2 || !strings.Contains(sk.Body, "## Corrections") || !strings.Contains(sk.Body, "no, use make preview instead") {
		t.Errorf("skill after correction = %+v", sk)
	}
	if !events.infoContaining("Updated skill(s) from your correction: deploy-site") {
		t.Errorf("correction event missing: %+v", events.all())
	}
	outcomes, _ := h.st.SkillUsageOutcomes()
	if outcomes["deploy-site"]["corrected"] != 1 {
		t.Errorf("outcomes = %+v", outcomes)
	}
	// A second correction uses the now-current version.
	if _, err := h.skills.Save(skills.Skill{Name: "deploy-site", Description: sk.Description, Keywords: sk.Keywords, Body: "# Steps\n1. Run make preview."}, ""); err != nil {
		t.Fatal(err)
	}
	// Turn using the skill again, then correct.
	h.p.Enqueue(provider.Text("ran preview"), provider.Text("ok"))
	if _, err := h.r.RunTurn(context.Background(), "s1", "deploy the site again", TurnOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.r.RunTurn(context.Background(), "s1", "wrong, run the checks too", TurnOptions{}); err != nil {
		t.Fatal(err)
	}
	sk, _ = h.skills.Get("deploy-site")
	if sk.Version != 4 || !strings.Contains(sk.Body, "run the checks too") || strings.Count(sk.Body, "(correction)") != 1 {
		t.Errorf("second correction body = %q", sk.Body)
	}
}

func TestFailureFeedbackOnSkill(t *testing.T) {
	h := newHarness(t, harnessOpts{
		maxSteps: 2,
		learning: config.LearningConfig{Enabled: true, MinSteps: 4},
	})
	_, _ = h.skills.Save(skills.Skill{Name: "deploy-site", Description: "Deploy the site", Keywords: []string{"deploy"}, Body: "# Steps\n1. Run make deploy."}, "")
	h.p.Enqueue(
		provider.ToolCall("probe", "{}"),
		provider.ToolCall("probe", "{}"),
		provider.ToolCall("probe", "{}"),
	)
	var events eventLog
	_, err := h.r.RunTurn(context.Background(), "s1", "deploy the site", TurnOptions{OnEvent: events.add})
	if !errors.Is(err, ErrStepLimit) {
		t.Fatalf("err = %v", err)
	}
	sk, _ := h.skills.Get("deploy-site")
	if sk.Version != 2 || !strings.Contains(sk.Body, "## Troubleshooting") || !strings.Contains(sk.Body, "step limit") {
		t.Errorf("skill after failure = %+v", sk)
	}
	if !events.infoContaining(`Skill "deploy-site" updated to v2 after failure`) {
		t.Errorf("failure feedback event missing: %+v", events.all())
	}
	outcomes, _ := h.st.SkillUsageOutcomes()
	if outcomes["deploy-site"]["failed"] != 1 {
		t.Errorf("outcomes = %+v", outcomes)
	}
}

func TestCancelledRunDoesNotBlameSkill(t *testing.T) {
	h := newHarness(t, harnessOpts{learning: config.LearningConfig{Enabled: true, MinSteps: 4}})
	_, _ = h.skills.Save(skills.Skill{Name: "deploy-site", Description: "Deploy", Keywords: []string{"deploy"}, Body: "# Steps\n1. Run."}, "")
	h.p.HangOnCall(1)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	_, err := h.r.RunTurn(ctx, "s1", "deploy the site", TurnOptions{})
	if !errors.Is(err, ErrInterrupted) {
		t.Fatalf("err = %v", err)
	}
	sk, _ := h.skills.Get("deploy-site")
	if sk.Version != 1 {
		t.Errorf("cancelled run changed the skill: %+v", sk)
	}
}

func TestRecordCorrection(t *testing.T) {
	h := newHarness(t, harnessOpts{learning: config.LearningConfig{Enabled: true, MinSteps: 4}})
	// No skills used yet.
	if updated, err := h.r.RecordCorrection("s1", "note"); err != nil || updated != nil {
		t.Errorf("no-skill correction = %v, %v", updated, err)
	}
	_, _ = h.skills.Save(skills.Skill{Name: "deploy-site", Description: "Deploy", Keywords: []string{"deploy"}, Body: "# Steps\n1. Run."}, "")
	if err := h.st.SetKV("last_skills:s1", "deploy-site"); err != nil {
		t.Fatal(err)
	}
	updated, err := h.r.RecordCorrection("s1", "use the preview flag")
	if err != nil || len(updated) != 1 || updated[0] != "deploy-site" {
		t.Fatalf("RecordCorrection = %v, %v", updated, err)
	}
	sk, _ := h.skills.Get("deploy-site")
	if !strings.Contains(sk.Body, "Correction: use the preview flag") {
		t.Errorf("body = %q", sk.Body)
	}
	// A note that already says correction is not prefixed twice.
	_ = h.st.SetKV("last_skills:s1", "deploy-site")
	if _, err := h.r.RecordCorrection("s1", "Correction: tests must run"); err != nil {
		t.Fatal(err)
	}
	sk, _ = h.skills.Get("deploy-site")
	if strings.Contains(sk.Body, "Correction: Correction:") || !strings.Contains(sk.Body, "Correction: tests must run") {
		t.Errorf("prefix handling = %q", sk.Body)
	}
	// Empty note adds nothing dangerous.
	_ = h.st.SetKV("last_skills:s1", "deploy-site")
	if _, err := h.r.RecordCorrection("s1", ""); err != nil {
		t.Fatal(err)
	}
	// Without a skills manager it is a no-op.
	h.r.skills = nil
	if updated, err := h.r.RecordCorrection("s1", "x"); err != nil || updated != nil {
		t.Errorf("nil skills correction = %v, %v", updated, err)
	}
}

func TestMemoryNudge(t *testing.T) {
	h := newHarness(t, harnessOpts{
		learning: config.LearningConfig{Enabled: false},
		memCfg:   config.MemoryConfig{Enabled: true, NudgeEvery: 2},
	})
	h.p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) {
		all := ""
		for _, m := range req.Messages {
			all += m.Content + "\n"
		}
		if strings.Contains(all, provider.MemoryReviewMarker) {
			return provider.Text(`[{"kind":"user","key":"editor","content":"Neovim"},{"kind":"work","key":"project","content":"Trellis"}]`), nil
		}
		return provider.Text("noted"), nil
	})
	var events eventLog
	if _, err := h.r.RunTurn(context.Background(), "s1", "I like Neovim", TurnOptions{OnEvent: events.add}); err != nil {
		t.Fatal(err)
	}
	if events.count(EventMemory) != 0 {
		t.Error("memory reviewed before NudgeEvery turns")
	}
	facts, _ := h.mem.List("")
	if len(facts) != 0 {
		t.Errorf("facts after one turn = %+v", facts)
	}
	// The memory prompt block is included on later turns.
	if _, err := h.r.RunTurn(context.Background(), "s1", "we build Trellis", TurnOptions{OnEvent: events.add}); err != nil {
		t.Fatal(err)
	}
	ev, ok := events.first(EventMemory)
	if !ok || len(ev.Facts) != 2 {
		t.Fatalf("memory event = %+v", ev)
	}
	facts, _ = h.mem.List("")
	if len(facts) != 2 {
		t.Errorf("facts after two turns = %+v", facts)
	}
	if n, _ := h.st.GetKV("nudge:s1"); n != "0" {
		t.Errorf("nudge counter not reset: %q", n)
	}
	// Third turn: the system prompt now includes saved memory.
	h.p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) { return provider.Text("ok"), nil })
	if _, err := h.r.RunTurn(context.Background(), "s1", "hello", TurnOptions{NoMemoryNudge: true}); err != nil {
		t.Fatal(err)
	}
	reqs := h.p.Requests()
	sys := reqs[len(reqs)-1].Messages[0].Content
	if !strings.Contains(sys, "# Memory") || !strings.Contains(sys, "- editor: Neovim") || !strings.Contains(sys, "- project: Trellis") {
		t.Errorf("memory block missing:\n%s", sys)
	}
	// EndOfSession triggers a review immediately.
	h.p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) {
		all := ""
		for _, m := range req.Messages {
			all += m.Content + "\n"
		}
		if strings.Contains(all, provider.MemoryReviewMarker) {
			return provider.Text(`[{"kind":"work","key":"release","content":"Weekly on Fridays"}]`), nil
		}
		return provider.Text("bye"), nil
	})
	var events2 eventLog
	if _, err := h.r.RunTurn(context.Background(), "s1", "that's all for today", TurnOptions{OnEvent: events2.add, EndOfSession: true}); err != nil {
		t.Fatal(err)
	}
	if events2.count(EventMemory) != 1 {
		t.Errorf("end-of-session memory event = %d", events2.count(EventMemory))
	}
	if f, _ := h.mem.List("work"); len(f) != 2 {
		t.Errorf("work facts = %+v", f)
	}
}

func TestMemoryNudgeDisabled(t *testing.T) {
	h := newHarness(t, harnessOpts{
		learning: config.LearningConfig{Enabled: false},
		memCfg:   config.MemoryConfig{Enabled: false, NudgeEvery: 1},
	})
	h.p.Enqueue(provider.Text("answer"))
	var events eventLog
	if _, err := h.r.RunTurn(context.Background(), "s1", "remember that I like tea", TurnOptions{OnEvent: events.add, EndOfSession: true}); err != nil {
		t.Fatal(err)
	}
	if events.count(EventMemory) != 0 || h.p.CallCount() != 1 {
		t.Errorf("disabled memory reviewed: calls=%d events=%+v", h.p.CallCount(), events.all())
	}
	// NoMemoryNudge suppresses the review even when enabled.
	h2 := newHarness(t, harnessOpts{
		learning: config.LearningConfig{Enabled: false},
		memCfg:   config.MemoryConfig{Enabled: true, NudgeEvery: 1},
	})
	h2.p.Enqueue(provider.Text("answer"))
	if _, err := h2.r.RunTurn(context.Background(), "s1", "remember that I like tea", TurnOptions{NoMemoryNudge: true, EndOfSession: true}); err != nil {
		t.Fatal(err)
	}
	if h2.p.CallCount() != 1 {
		t.Errorf("NoMemoryNudge still reviewed: calls=%d", h2.p.CallCount())
	}
	if f, _ := h2.mem.List(""); len(f) != 0 {
		t.Errorf("facts saved despite NoMemoryNudge: %+v", f)
	}
}

func TestCompress(t *testing.T) {
	h := newHarness(t, harnessOpts{learning: config.LearningConfig{Enabled: false}})
	_, _ = h.st.EnsureSession("s1", "Chat", "cli")
	for i := 0; i < 3; i++ {
		_, _ = h.st.AddMessage("s1", llm.Message{Role: llm.RoleUser, Content: "question " + string(rune('a'+i))})
		_, _ = h.st.AddMessage("s1", llm.Message{Role: llm.RoleAssistant, Content: "answer " + string(rune('a'+i))})
	}
	summary, err := h.r.Compress(context.Background(), "s1", 2)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary, "User asked: question a") || !strings.Contains(summary, "Assistant: answer c") {
		t.Errorf("summary = %q", summary)
	}
	sess, _ := h.st.GetSession("s1")
	if sess.Summary != summary {
		t.Errorf("stored summary = %q", sess.Summary)
	}
	msgs, _ := h.st.ListMessages("s1")
	if len(msgs) != 2 || msgs[0].Message.Content != "question c" {
		t.Errorf("messages after compress = %+v", msgs)
	}
	// The next turn includes the summary in its system prompt.
	h.p.Enqueue(provider.Text("after compress"))
	if _, err := h.r.RunTurn(context.Background(), "s1", "continue", TurnOptions{}); err != nil {
		t.Fatal(err)
	}
	reqs := h.p.Requests()
	if !strings.Contains(reqs[0].Messages[0].Content, "# Earlier conversation summary") || !strings.Contains(reqs[0].Messages[0].Content, "User asked: question a") {
		t.Errorf("summary missing from system prompt:\n%s", reqs[0].Messages[0].Content)
	}
	// Compressing again appends to the summary.
	if _, err := h.r.Compress(context.Background(), "s1", 2); err != nil {
		t.Fatal(err)
	}
	sess, _ = h.st.GetSession("s1")
	if strings.Count(sess.Summary, "User asked:") < 2 || !strings.Contains(sess.Summary, "\n") {
		t.Errorf("appended summary = %q", sess.Summary)
	}
	// Missing session and empty session.
	if _, err := h.r.Compress(context.Background(), "missing", 2); err == nil {
		t.Error("missing session should fail")
	}
	_, _ = h.st.CreateSession("empty", "Empty", "cli")
	if s, err := h.r.Compress(context.Background(), "empty", 2); err != nil || s != "" {
		t.Errorf("empty compress = %q, %v", s, err)
	}
	// A failing summarizer surfaces the error and leaves messages alone.
	h.r.SetSummarizer(errSummarizer{})
	if _, err := h.r.Compress(context.Background(), "s1", 2); err == nil || !strings.Contains(err.Error(), "summarizer down") {
		t.Errorf("summarizer error = %v", err)
	}
	if msgs, _ := h.st.ListMessages("s1"); len(msgs) != 2 {
		t.Errorf("messages changed on summarizer failure: %d", len(msgs))
	}
}

type errSummarizer struct{}

func (errSummarizer) Summarize(ctx context.Context, msgs []llm.Message) (string, error) {
	return "", errors.New("summarizer down")
}

func TestCompressTruncatesLongSummary(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	_, _ = h.st.EnsureSession("s1", "Chat", "cli")
	_, _ = h.st.AddMessage("s1", llm.Message{Role: llm.RoleUser, Content: "hello"})
	h.r.SetSummarizer(longSummarizer{})
	summary, err := h.r.Compress(context.Background(), "s1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len([]rune(summary)) != 4000 {
		t.Errorf("summary length = %d runes, want 4000", len([]rune(summary)))
	}
	// keep 0 leaves messages in place (TrimMessages is a no-op for 0).
	if msgs, _ := h.st.ListMessages("s1"); len(msgs) != 1 {
		t.Errorf("messages = %d", len(msgs))
	}
}

type longSummarizer struct{}

func (longSummarizer) Summarize(ctx context.Context, msgs []llm.Message) (string, error) {
	return strings.Repeat("x", 5000), nil
}

func TestRequestMessagesTrimming(t *testing.T) {
	msgs := []llm.Message{{Role: llm.RoleSystem, Content: "s"}}
	for i := 0; i < 120; i++ {
		role := llm.RoleUser
		if i%2 == 1 {
			role = llm.RoleAssistant
		}
		msgs = append(msgs, llm.Message{Role: role, Content: "m"})
	}
	got := requestMessages(msgs)
	if len(got) > maxRequestMessages {
		t.Fatalf("len = %d, want <= %d", len(got), maxRequestMessages)
	}
	if got[0].Role != llm.RoleUser {
		t.Errorf("trimmed request should start at a user message, got %s", got[0].Role)
	}
	if got[len(got)-1].Content != "m" {
		t.Error("newest message missing")
	}
	// Short history is cloned, not shared.
	short := []llm.Message{{Role: llm.RoleUser, Content: "hi"}}
	cp := requestMessages(short)
	cp[0].Content = "changed"
	if short[0].Content != "hi" {
		t.Error("requestMessages shares memory with the caller")
	}
	// Only tool messages in the tail: falls back to the newest window.
	var toolsOnly []llm.Message
	for i := 0; i < 90; i++ {
		toolsOnly = append(toolsOnly, llm.Message{Role: llm.RoleTool, Content: "r"})
	}
	if got := requestMessages(toolsOnly); len(got) > maxRequestMessages {
		t.Errorf("tool-only trim len = %d", len(got))
	}
	// Integration: a long stored session sends a trimmed request.
	h := newHarness(t, harnessOpts{queue: []llm.Response{provider.Text("ok")}})
	_, _ = h.st.EnsureSession("long", "Long", "cli")
	for i := 0; i < 100; i++ {
		role := llm.RoleUser
		if i%2 == 1 {
			role = llm.RoleAssistant
		}
		_, _ = h.st.AddMessage("long", llm.Message{Role: role, Content: "old message"})
	}
	if _, err := h.r.RunTurn(context.Background(), "long", "latest question", TurnOptions{}); err != nil {
		t.Fatal(err)
	}
	req := h.p.Requests()[0]
	if len(req.Messages) > maxRequestMessages+1 {
		t.Errorf("provider request has %d messages, want <= %d", len(req.Messages), maxRequestMessages+1)
	}
	if req.Messages[len(req.Messages)-1].Content != "latest question" {
		t.Errorf("last message = %q", req.Messages[len(req.Messages)-1].Content)
	}
	if req.Messages[1].Role != llm.RoleUser {
		t.Errorf("first non-system message role = %s", req.Messages[1].Role)
	}
}

func TestSubagentSpawn(t *testing.T) {
	t.Run("basic spawn", func(t *testing.T) {
		h := newHarness(t, harnessOpts{
			queue: []llm.Response{provider.ToolCall("probe", `{"v":"child"}`), provider.Text("child finished")},
		})
		h.rt.Subagents = h.r
		if _, ok := h.r.Registry().Get("subagent"); !ok {
			// The registry was built before the spawner was attached; rebuild.
			h.r.SetRegistry(tools.Build(h.rt))
			if err := h.r.Registry().RegisterFunc(llm.ToolSpec{Name: "probe", Description: "probe"}, func(ctx context.Context, args json.RawMessage) (tools.Result, error) {
				return tools.Result{Output: "probe", Display: "probe"}, nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		out, err := h.r.Spawn(context.Background(), "do the child task", 3)
		if err != nil {
			t.Fatalf("Spawn: %v", err)
		}
		if out != "child finished" {
			t.Errorf("output = %q", out)
		}
		// The child got its own session on the subagent platform.
		sessions, _ := h.st.ListSessions(10)
		foundChild := false
		for _, s := range sessions {
			if s.Platform == "subagent" && strings.HasPrefix(s.ID, "sub-") && s.Title == "do the child task" {
				foundChild = true
			}
		}
		if !foundChild {
			t.Errorf("child session missing: %+v", sessions)
		}
		// Child requests carry the subagent prompt; learning and memory were off.
		reqs := h.p.Requests()
		if len(reqs) != 2 {
			t.Fatalf("provider calls = %d, want 2", len(reqs))
		}
		if !strings.Contains(reqs[0].Messages[0].Content, "# Subagent") || !strings.Contains(reqs[0].Messages[0].Content, "depth 1 (max 2)") {
			t.Errorf("child system prompt = %q", reqs[0].Messages[0].Content)
		}
	})
	t.Run("spawned through the tool", func(t *testing.T) {
		h := newHarness(t, harnessOpts{
			queue: []llm.Response{
				provider.ToolCall("subagent", `{"task":"child task","max_steps":2}`),
				provider.Text("child answer"),
				provider.Text("parent answer"),
			},
		})
		h.rt.Subagents = h.r
		h.r.SetRegistry(tools.Build(h.rt))
		h.r.Registry().RegisterFunc(llm.ToolSpec{Name: "probe", Description: "probe"}, func(ctx context.Context, args json.RawMessage) (tools.Result, error) {
			return tools.Result{Output: "probe"}, nil
		})
		res, err := h.r.RunTurn(context.Background(), "s1", "use a helper", TurnOptions{})
		if err != nil || res.FinalText != "parent answer" || res.ToolCalls != 1 {
			t.Fatalf("parent turn = %+v, %v", res, err)
		}
		msgs, _ := h.st.ListMessages("s1")
		gotChild := false
		for _, m := range msgs {
			if m.Message.Role == llm.RoleTool && m.Message.Content == "child answer" {
				gotChild = true
			}
		}
		if !gotChild {
			t.Errorf("child answer not returned to parent: %+v", msgs)
		}
	})
	t.Run("empty task", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		if _, err := h.r.Spawn(context.Background(), "  ", 0); err == nil {
			t.Error("empty task should fail")
		}
	})
	t.Run("depth limit", func(t *testing.T) {
		h := newHarness(t, harnessOpts{maxDepth: 2})
		ctx := context.WithValue(context.Background(), depthKey{}, 2)
		_, err := h.r.Spawn(ctx, "too deep", 1)
		if !errors.Is(err, ErrSubagentLimit) || !strings.Contains(err.Error(), "depth 3 exceeds max depth 2") {
			t.Fatalf("depth error = %v", err)
		}
		// At depth 1 a child at depth 2 is allowed.
		h.p.Enqueue(provider.Text("depth two ok"))
		ctx = context.WithValue(context.Background(), depthKey{}, 1)
		out, err := h.r.Spawn(ctx, "ok depth", 1)
		if err != nil || out != "depth two ok" {
			t.Errorf("depth 2 spawn = %q, %v", out, err)
		}
	})
	t.Run("child depth increments", func(t *testing.T) {
		// A child calling the subagent tool reaches depth 2, and the grandchild
		// at depth 3 is refused. Script: parent -> subagent tool -> child ->
		// subagent tool -> grandchild attempt fails as a tool error.
		h := newHarness(t, harnessOpts{
			maxDepth: 2,
			queue: []llm.Response{
				provider.ToolCall("subagent", `{"task":"level one"}`),
				provider.ToolCall("subagent", `{"task":"level two"}`),
				provider.ToolCall("subagent", `{"task":"level three"}`),
				provider.Text("grandchild done"),
				provider.Text("child done"),
				provider.Text("parent done"),
			},
		})
		h.rt.Subagents = h.r
		h.r.SetRegistry(tools.Build(h.rt))
		res, err := h.r.RunTurn(context.Background(), "s1", "go deep", TurnOptions{})
		if err != nil || res.FinalText != "parent done" {
			t.Fatalf("turn = %+v, %v", res, err)
		}
		calls, _ := h.st.ListToolCalls("", 20)
		var limitErr string
		for _, c := range calls {
			if c.Name == "subagent" && c.IsError {
				limitErr = c.Output
			}
		}
		if !strings.Contains(limitErr, "max depth") {
			t.Errorf("grandchild depth limit error not recorded: %+v", calls)
		}
	})
	t.Run("step budget", func(t *testing.T) {
		h := newHarness(t, harnessOpts{maxSteps: 6})
		for i := 0; i < 10; i++ {
			h.p.Enqueue(provider.ToolCall("probe", "{}"))
		}
		_, err := h.r.Spawn(context.Background(), "loop child", 2)
		if err == nil || !strings.Contains(err.Error(), "step limit") || !strings.Contains(err.Error(), "after 2 steps") {
			t.Fatalf("budget error = %v", err)
		}
		if h.p.CallCount() != 2 {
			t.Errorf("child provider calls = %d, want 2", h.p.CallCount())
		}
	})
	t.Run("budget clamped to parent max", func(t *testing.T) {
		h := newHarness(t, harnessOpts{maxSteps: 2})
		for i := 0; i < 6; i++ {
			h.p.Enqueue(provider.ToolCall("probe", "{}"))
		}
		_, err := h.r.Spawn(context.Background(), "loop child", 99)
		if err == nil || !strings.Contains(err.Error(), "after 2 steps") {
			t.Fatalf("clamped budget error = %v", err)
		}
	})
	t.Run("child uses default budget", func(t *testing.T) {
		h := newHarness(t, harnessOpts{maxSteps: 20})
		for i := 0; i < 10; i++ {
			h.p.Enqueue(provider.Text("answer " + string(rune('0'+i))))
		}
		// With maxSteps 0 the child gets defaultChildSteps (8) which is below
		// the parent's 20; just check a single-step child succeeds.
		h.p = provider.NewQueued(provider.Text("child ok"))
		r, _ := New(Options{Provider: h.p, Store: h.st, Registry: h.r.Registry(), Runtime: h.rt, MaxSteps: 20, Skills: h.skills, Memory: h.mem})
		out, err := r.Spawn(context.Background(), "quick", 0)
		if err != nil || out != "child ok" {
			t.Errorf("default budget spawn = %q, %v", out, err)
		}
	})
	t.Run("child steps clamped between 1 and parent max", func(t *testing.T) {
		h := newHarness(t, harnessOpts{maxSteps: 1})
		for i := 0; i < 4; i++ {
			h.p.Enqueue(provider.ToolCall("probe", "{}"))
		}
		_, err := h.r.Spawn(context.Background(), "tiny budget", 5)
		if err == nil || !strings.Contains(err.Error(), "after 1 steps") {
			t.Fatalf("clamp low error = %v", err)
		}
	})
}

func TestSubagentCancellation(t *testing.T) {
	t.Run("parent context cancels the child", func(t *testing.T) {
		h := newHarness(t, harnessOpts{})
		h.p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) {
			return llm.Response{}, errors.New("should not be reached")
		})
		h.p.HangOnCall(1)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(40 * time.Millisecond)
			cancel()
		}()
		_, err := h.r.Spawn(ctx, "long child task", 5)
		if err == nil || !strings.Contains(err.Error(), "subagent cancelled") || !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel error = %v", err)
		}
		// The slot is released: a new child can still run.
		h.p.Enqueue(provider.Text("after cancel"))
		out, err := h.r.Spawn(context.Background(), "fresh child", 2)
		if err != nil || out != "after cancel" {
			t.Errorf("spawn after cancel = %q, %v", out, err)
		}
	})
	t.Run("count limit", func(t *testing.T) {
		h := newHarness(t, harnessOpts{maxKids: 2, maxSteps: 5})
		release := make(chan struct{})
		twoStarted := make(chan struct{}, 2)
		var mu sync.Mutex
		started := 0
		h.p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) {
			mu.Lock()
			started++
			n := started
			mu.Unlock()
			if n <= 2 {
				twoStarted <- struct{}{}
			}
			<-release
			return provider.Text("child done"), nil
		})
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				out, err := h.r.Spawn(context.Background(), "child task "+string(rune('a'+i)), 1)
				if err != nil {
					errs <- err
					return
				}
				if out != "child done" {
					errs <- errors.New("unexpected output " + out)
				}
			}(i)
		}
		<-twoStarted
		<-twoStarted
		// Both slots are busy now; the third spawn is refused immediately.
		_, err := h.r.Spawn(context.Background(), "third child", 1)
		if !errors.Is(err, ErrSubagentLimit) || !strings.Contains(err.Error(), "subagents already running") {
			t.Fatalf("count limit error = %v", err)
		}
		close(release)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("child error: %v", err)
		}
		// After they finish, spawning works again.
		h.p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) { return provider.Text("slot free"), nil })
		out, err := h.r.Spawn(context.Background(), "after release", 1)
		if err != nil || out != "slot free" {
			t.Errorf("spawn after release = %q, %v", out, err)
		}
	})
}

func TestConcurrentTurns(t *testing.T) {
	h := newHarness(t, harnessOpts{learning: config.LearningConfig{Enabled: false}})
	h.p.SetOnChat(func(req llm.Request, call int) (llm.Response, error) {
		last := req.Messages[len(req.Messages)-1].Content
		return provider.Text("reply to " + last), nil
	})
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sid := "concurrent-" + string(rune('a'+i))
			res, err := h.r.RunTurn(context.Background(), sid, "hello "+sid, TurnOptions{})
			if err != nil {
				t.Errorf("session %s: %v", sid, err)
				return
			}
			if res.FinalText != "reply to hello "+sid {
				t.Errorf("session %s got %q", sid, res.FinalText)
			}
		}(i)
	}
	wg.Wait()
	sessions, _ := h.st.ListSessions(20)
	if len(sessions) != 6 {
		t.Errorf("sessions = %d, want 6", len(sessions))
	}
}

func TestPromptHelpers(t *testing.T) {
	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: "sys"},
		{Role: llm.RoleUser, Content: "hello"},
		{Role: llm.RoleAssistant, Content: "calling a tool", ToolCalls: []llm.ToolCall{{ID: "1", Name: "read_file", Arguments: `{"path":"a.txt"}`}}},
		{Role: llm.RoleTool, Content: "file contents", Name: "read_file"},
		{Role: llm.RoleAssistant, Content: "final answer"},
	}
	tr := Transcript(msgs, 0)
	for _, want := range []string{"USER: hello", "ASSISTANT: calling a tool", `TOOL CALL: read_file {"path":"a.txt"}`, "TOOL RESULT (read_file): file contents", "ASSISTANT: final answer"} {
		if !strings.Contains(tr, want) {
			t.Errorf("Transcript missing %q:\n%s", want, tr)
		}
	}
	if strings.Contains(tr, "sys") {
		t.Errorf("Transcript should skip system messages:\n%s", tr)
	}
	short := Transcript(msgs, 40)
	if len(short) > 120 || !strings.Contains(short, "earlier lines omitted") {
		t.Errorf("short transcript = %q", short)
	}
	long := Transcript([]llm.Message{{Role: llm.RoleUser, Content: strings.Repeat("word ", 500)}}, 0)
	if len(long) > 1300 {
		t.Errorf("Transcript did not clip long content: %d bytes", len(long))
	}
	if got := Transcript(nil, 100); got != "" {
		t.Errorf("empty transcript = %q", got)
	}

	input := BuildSkillDraftInput("  make a report  ", "USER: hi")
	if !strings.Contains(input, "Original task:\nmake a report") || !strings.Contains(input, "Run transcript:\nUSER: hi") {
		t.Errorf("draft input = %q", input)
	}
	if big := BuildSkillDraftInput("task", strings.Repeat("x", 9000)); !strings.Contains(big, "(truncated)") || len(big) > 7300 {
		t.Errorf("draft input not truncated: %d", len(big))
	}

	cases := []struct {
		name, in, want string
	}{
		{"plain", "---\nname: a\n---\nbody", "---\nname: a\n---\nbody\n"},
		{"fenced", "```markdown\n---\nname: a\n---\nbody\n```", "---\nname: a\n---\nbody\n"},
		{"fenced no language", "```\n---\nname: a\n---\nbody\n```\n", "---\nname: a\n---\nbody\n"},
		{"prose before", "Here you go:\n---\nname: a\n---\nbody\nThanks", "---\nname: a\n---\nbody\nThanks\n"},
		{"no front matter", "just text", ""},
		{"empty", "", ""},
		{"unclosed fence", "```", ""},
	}
	for _, tc := range cases {
		t.Run("extract "+tc.name, func(t *testing.T) {
			if got := extractSkillMarkdown(tc.in); got != tc.want {
				t.Errorf("extractSkillMarkdown(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	kw := deriveKeywords("Please make a report from the notes with care", "make-report")
	if len(kw) == 0 || len(kw) > 8 {
		t.Fatalf("keywords = %v", kw)
	}
	joined := strings.Join(kw, ",")
	for _, banned := range []string{"please", "make", "with", "the"} {
		if strings.Contains(joined, banned) {
			t.Errorf("stop word %q in keywords: %v", banned, kw)
		}
	}
	if !strings.Contains(joined, "report") || !strings.Contains(joined, "notes") {
		t.Errorf("keywords missing task words: %v", kw)
	}

	corrections := map[string]bool{
		"no, use the other file": true, "No that is not it": true, "wrong tool": true, "Actually run make": true,
		"that's wrong": true, "you should use tabs": true, "instead of that": true, "don't do that": true,
		"hello there": false, "run the tests": false, "": false,
	}
	for in, want := range corrections {
		if got := isCorrectionText(in); got != want {
			t.Errorf("isCorrectionText(%q) = %v, want %v", in, got, want)
		}
	}
	if got := oneLine("  hello \n  world  ", 20); got != "hello world" {
		t.Errorf("oneLine = %q", got)
	}
	if got := oneLine(strings.Repeat("a", 100), 10); len(got) != 13 || !strings.HasSuffix(got, "...") {
		t.Errorf("oneLine long = %q", got)
	}
	if got := clip("héllo", 2); !strings.HasPrefix(got, "h") || !strings.HasSuffix(got, "...") {
		t.Errorf("clip = %q", got)
	}
}
