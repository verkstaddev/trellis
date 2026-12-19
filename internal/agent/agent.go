// Package agent runs the tool-calling loop. It streams text, executes tools,
// logs every call, handles cancellation and mid-turn redirects, limits steps,
// and drives the learning loop (skill drafts, feedback, memory review).
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/auzzybuilds/trellis/internal/config"
	"github.com/auzzybuilds/trellis/internal/llm"
	"github.com/auzzybuilds/trellis/internal/memory"
	"github.com/auzzybuilds/trellis/internal/security"
	"github.com/auzzybuilds/trellis/internal/skills"
	"github.com/auzzybuilds/trellis/internal/store"
	"github.com/auzzybuilds/trellis/internal/tools"
)

// Errors returned by RunTurn. Wrapped errors keep the sentinel reachable.
var (
	// ErrStepLimit means the run used all allowed steps without a final answer.
	ErrStepLimit = errors.New("step limit reached")
	// ErrInterrupted means the run was cancelled by the user or the caller.
	ErrInterrupted = errors.New("run interrupted")
	// ErrSubagentLimit means the depth or count limit blocked a subagent.
	ErrSubagentLimit = errors.New("subagent limit reached")
)

// EventType names a streamed agent event.
type EventType string

const (
	EventStep       EventType = "step"
	EventTextDelta  EventType = "text_delta"
	EventText       EventType = "text"
	EventToolStart  EventType = "tool_start"
	EventToolEnd    EventType = "tool_end"
	EventInfo       EventType = "info"
	EventSkillDraft EventType = "skill_draft"
	EventMemory     EventType = "memory"
	EventError      EventType = "error"
)

// Event is one item in the turn's event stream.
type Event struct {
	Type      EventType
	SessionID string
	Step      int
	Text      string
	Tool      string
	Args      string
	Output    string
	IsError   bool
	Duration  time.Duration
	Err       error
	Draft     *skills.Skill
	Facts     []store.Memory
	Usage     llm.Usage
}

// TurnOptions are per-turn settings.
type TurnOptions struct {
	OnEvent       func(Event)
	Redirect      <-chan string
	Platform      string
	ForceLearn    bool
	DisableLearn  bool
	EndOfSession  bool
	NoMemoryNudge bool
}

// TurnResult summarizes one completed turn.
type TurnResult struct {
	SessionID    string
	FinalText    string
	Steps        int
	ToolCalls    int
	Usage        llm.Usage
	SkillsUsed   []string
	DraftedSkill *skills.Skill
	MemorySaved  []store.Memory
}

// Options configures a Runner.
type Options struct {
	Provider     llm.Provider
	Model        string
	MaxTokens    int
	Temperature  float64
	MaxSteps     int
	SystemPrompt string
	Registry     *tools.Registry
	Runtime      *tools.Runtime
	Store        *store.Store
	Skills       *skills.Manager
	Memory       *memory.Manager
	Learning     config.LearningConfig
	MemoryCfg    config.MemoryConfig
	MaxDepth     int
	MaxChildren  int
}

// Runner executes turns. It is safe for concurrent use.
type Runner struct {
	provider     llm.Provider
	modelMu      sync.RWMutex
	model        string
	maxTokens    int
	temperature  float64
	maxSteps     int
	systemPrompt string
	registry     *tools.Registry
	runtime      *tools.Runtime
	store        *store.Store
	skills       *skills.Manager
	memory       *memory.Manager
	learning     config.LearningConfig
	memoryCfg    config.MemoryConfig
	maxDepth     int
	maxChildren  int
	depth        int
	state        *subagentState
	emitMu       sync.Mutex
	summarizer   memory.Summarizer
	now          func() time.Time
}

// New validates options and returns a Runner.
func New(opts Options) (*Runner, error) {
	if opts.Provider == nil {
		return nil, errors.New("agent: provider is required")
	}
	if opts.Store == nil {
		return nil, errors.New("agent: store is required")
	}
	if opts.Registry == nil {
		opts.Registry = tools.NewRegistry()
	}
	if opts.MaxSteps < 1 {
		opts.MaxSteps = 24
	}
	if opts.MaxTokens < 1 {
		opts.MaxTokens = 2048
	}
	if opts.MaxDepth < 1 {
		opts.MaxDepth = 2
	}
	if opts.MaxChildren < 1 {
		opts.MaxChildren = 6
	}
	if opts.Learning.MinSteps < 1 {
		opts.Learning.MinSteps = 4
	}
	if opts.MemoryCfg.NudgeEvery < 1 {
		opts.MemoryCfg.NudgeEvery = 8
	}
	if opts.SystemPrompt == "" {
		opts.SystemPrompt = DefaultSystemPrompt
	}
	r := &Runner{
		provider:     opts.Provider,
		model:        opts.Model,
		maxTokens:    opts.MaxTokens,
		temperature:  opts.Temperature,
		maxSteps:     opts.MaxSteps,
		systemPrompt: opts.SystemPrompt,
		registry:     opts.Registry,
		runtime:      opts.Runtime,
		store:        opts.Store,
		skills:       opts.Skills,
		memory:       opts.Memory,
		learning:     opts.Learning,
		memoryCfg:    opts.MemoryCfg,
		maxDepth:     opts.MaxDepth,
		maxChildren:  opts.MaxChildren,
		state:        &subagentState{},
		now:          time.Now,
	}
	if r.model == "" {
		r.model = "mock-model"
	}
	return r, nil
}

// Model returns the active model name.
func (r *Runner) Model() string {
	r.modelMu.RLock()
	defer r.modelMu.RUnlock()
	return r.model
}

// SetModel changes the model used for later calls.
func (r *Runner) SetModel(model string) {
	r.modelMu.Lock()
	defer r.modelMu.Unlock()
	if strings.TrimSpace(model) != "" {
		r.model = strings.TrimSpace(model)
	}
}

// ProviderName returns the provider name.
func (r *Runner) ProviderName() string { return r.provider.Name() }

// Registry returns the tool registry.
func (r *Runner) Registry() *tools.Registry { return r.registry }

// SetRegistry replaces the tool registry. Call it during setup, before the
// runner handles turns.
func (r *Runner) SetRegistry(reg *tools.Registry) {
	if reg != nil {
		r.registry = reg
	}
}

// Runtime returns the shared tool runtime.
func (r *Runner) Runtime() *tools.Runtime { return r.runtime }

// Store returns the backing store.
func (r *Runner) Store() *store.Store { return r.store }

// SetSummarizer installs the summarizer used by /compress.
func (r *Runner) SetSummarizer(s memory.Summarizer) { r.summarizer = s }

// SetClock replaces the clock (tests only).
func (r *Runner) SetClock(now func() time.Time) {
	if now != nil {
		r.now = now
	}
}

func (r *Runner) emit(opts TurnOptions, ev Event) {
	if opts.OnEvent == nil {
		return
	}
	r.emitMu.Lock()
	defer r.emitMu.Unlock()
	opts.OnEvent(ev)
}

// ---------------------------------------------------------------------------
// Redirects
// ---------------------------------------------------------------------------

type redirectControl struct {
	mu        sync.Mutex
	pending   []string
	cancel    context.CancelFunc
	triggered bool
}

func (rc *redirectControl) setCancel(c context.CancelFunc) {
	rc.mu.Lock()
	rc.cancel = c
	rc.mu.Unlock()
}

func (rc *redirectControl) consume() []string {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	out := rc.pending
	rc.pending = nil
	rc.triggered = false
	rc.cancel = nil
	return out
}

func (rc *redirectControl) isTriggered() bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return rc.triggered
}

// ---------------------------------------------------------------------------
// Turn
// ---------------------------------------------------------------------------

const maxRequestMessages = 80

// RunTurn processes one user message for a session and returns when the agent
// gives a final answer, hits the step limit, is cancelled, or fails.
func (r *Runner) RunTurn(ctx context.Context, sessionID, input string, opts TurnOptions) (*TurnResult, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return nil, errors.New("agent: empty input")
	}
	if sessionID == "" {
		sessionID = "default"
	}
	platform := opts.Platform
	if platform == "" {
		platform = "cli"
	}
	title := oneLine(input, 60)
	sess, err := r.store.EnsureSession(sessionID, title, platform)
	if err != nil {
		return nil, err
	}
	if sess.MessageCount == 0 && sess.Title != title {
		_ = r.store.SetSessionTitle(sessionID, title)
		sess.Title = title
	}

	// A correction of the previous turn improves the skill that was used.
	if r.learning.Enabled {
		if updated := r.maybeRecordCorrection(sessionID, input); len(updated) > 0 {
			r.emit(opts, Event{Type: EventInfo, SessionID: sessionID, Text: "Updated skill(s) from your correction: " + strings.Join(updated, ", ")})
		}
	}

	recs, err := r.store.ListMessages(sessionID)
	if err != nil {
		return nil, err
	}
	msgs := make([]llm.Message, 0, len(recs)+2)
	for _, rec := range recs {
		msgs = append(msgs, rec.Message)
	}
	if _, err := r.store.AddMessage(sessionID, llm.Message{Role: llm.RoleUser, Content: input}); err != nil {
		return nil, err
	}
	msgs = append(msgs, llm.Message{Role: llm.RoleUser, Content: input})
	if _, err := r.store.AddTurn(sessionID); err != nil {
		return nil, err
	}

	result := &TurnResult{SessionID: sessionID}
	skillsBlock := ""
	if r.skills != nil {
		skillsBlock = r.skills.PromptBlock(input, 2)
		for _, sk := range r.skills.Match(input, 2) {
			result.SkillsUsed = append(result.SkillsUsed, sk.Name)
			_ = r.store.RecordSkillUse(sk.Name, sessionID, "used")
		}
	}
	if len(result.SkillsUsed) > 0 {
		r.emit(opts, Event{Type: EventInfo, SessionID: sessionID, Text: "Using skill: " + strings.Join(result.SkillsUsed, ", ")})
		_ = r.store.SetKV("last_skills:"+sessionID, strings.Join(result.SkillsUsed, ","))
	} else {
		_ = r.store.DeleteKV("last_skills:" + sessionID)
	}

	rc := &redirectControl{}
	stopRedirect := make(chan struct{})
	if opts.Redirect != nil {
		go func() {
			for {
				select {
				case msg, ok := <-opts.Redirect:
					if !ok {
						return
					}
					msg = strings.TrimSpace(msg)
					if msg == "" {
						continue
					}
					rc.mu.Lock()
					rc.pending = append(rc.pending, msg)
					rc.triggered = true
					c := rc.cancel
					rc.mu.Unlock()
					if c != nil {
						c()
					}
				case <-stopRedirect:
					return
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	defer close(stopRedirect)

	var (
		finalText string
		finished  bool
		turnErr   error
		steps     int
		toolCalls int
	)

	for steps < r.maxSteps {
		// Inject any queued redirects as new user messages before the step.
		redirects := rc.consume()
		for _, msg := range redirects {
			if _, err := r.store.AddMessage(sessionID, llm.Message{Role: llm.RoleUser, Content: msg}); err != nil {
				turnErr = err
				break
			}
			msgs = append(msgs, llm.Message{Role: llm.RoleUser, Content: msg})
			r.emit(opts, Event{Type: EventInfo, SessionID: sessionID, Step: steps, Text: "Redirected: " + msg})
		}
		if turnErr != nil {
			break
		}
		if ctx.Err() != nil {
			turnErr = ErrInterrupted
			break
		}

		steps++
		stepCtx, stepCancel := context.WithCancel(ctx)
		rc.setCancel(stepCancel)

		systemPrompt := r.buildSystemPrompt(sess, skillsBlock)
		req := llm.Request{
			Model:       r.Model(),
			Messages:    append([]llm.Message{{Role: llm.RoleSystem, Content: systemPrompt}}, requestMessages(msgs)...),
			Tools:       r.registry.Specs(),
			MaxTokens:   r.maxTokens,
			Temperature: r.temperature,
		}
		r.emit(opts, Event{Type: EventStep, SessionID: sessionID, Step: steps})

		var (
			resp llm.Response
			perr error
		)
		if sp, ok := r.provider.(llm.StreamingProvider); ok && opts.OnEvent != nil {
			resp, perr = sp.Stream(stepCtx, req, func(d llm.Delta) {
				if d.Err == nil && d.Text != "" {
					r.emit(opts, Event{Type: EventTextDelta, SessionID: sessionID, Step: steps, Text: d.Text})
				}
			})
		} else {
			resp, perr = r.provider.Chat(stepCtx, req)
		}

		if perr != nil {
			rc.mu.Lock()
			rc.cancel = nil
			rc.mu.Unlock()
			stepCancel()
			if ctx.Err() != nil {
				turnErr = ErrInterrupted
				break
			}
			if rc.isTriggered() {
				continue // the redirect is injected at the top of the loop
			}
			turnErr = fmt.Errorf("provider: %w", perr)
			break
		}
		if rc.isTriggered() && ctx.Err() == nil {
			// A redirect arrived just as the reply finished; drop it and let
			// the user's new message steer the next step.
			rc.mu.Lock()
			rc.cancel = nil
			rc.mu.Unlock()
			stepCancel()
			continue
		}

		result.Usage.PromptTokens += resp.Usage.PromptTokens
		result.Usage.CompletionTokens += resp.Usage.CompletionTokens
		result.Usage.TotalTokens += resp.Usage.TotalTokens
		if resp.Usage.TotalTokens == 0 && (resp.Usage.PromptTokens > 0 || resp.Usage.CompletionTokens > 0) {
			result.Usage.TotalTokens = result.Usage.PromptTokens + result.Usage.CompletionTokens
		}
		if err := r.store.AddUsage(sessionID, firstNonEmpty(resp.Model, r.Model()), resp.Usage); err != nil {
			turnErr = err
			break
		}

		if len(resp.Message.ToolCalls) == 0 {
			finalText = resp.Message.Content
			assistant := llm.Message{Role: llm.RoleAssistant, Content: finalText}
			if _, err := r.store.AddMessage(sessionID, assistant); err != nil {
				turnErr = err
				break
			}
			msgs = append(msgs, assistant)
			r.emit(opts, Event{Type: EventText, SessionID: sessionID, Step: steps, Text: finalText, Usage: resp.Usage})
			finished = true
			rc.mu.Lock()
			rc.cancel = nil
			rc.mu.Unlock()
			stepCancel()
			break
		}

		assistant := llm.Message{Role: llm.RoleAssistant, Content: resp.Message.Content, ToolCalls: resp.Message.ToolCalls}
		if _, err := r.store.AddMessage(sessionID, assistant); err != nil {
			turnErr = err
			break
		}
		msgs = append(msgs, assistant)
		if strings.TrimSpace(resp.Message.Content) != "" {
			r.emit(opts, Event{Type: EventText, SessionID: sessionID, Step: steps, Text: resp.Message.Content})
		}

		outcomes := r.executeTools(stepCtx, sessionID, steps, resp.Message.ToolCalls, opts)
		rc.mu.Lock()
		rc.cancel = nil
		rc.mu.Unlock()
		stepCancel()

		for _, out := range outcomes {
			toolMsg := llm.Message{Role: llm.RoleTool, Content: out.output, ToolCallID: out.call.ID, Name: out.call.Name}
			// Store and index a redacted copy so the session database, search
			// and the status page never hold raw secrets. The model still gets
			// the raw output for this step.
			stored := toolMsg
			stored.Content = security.Redact(out.output)
			if _, err := r.store.AddMessage(sessionID, stored); err != nil && turnErr == nil {
				turnErr = err
			}
			msgs = append(msgs, toolMsg)
		}
		toolCalls += len(resp.Message.ToolCalls)

		if ctx.Err() != nil {
			turnErr = ErrInterrupted
			break
		}
		// Otherwise the next iteration handles logs and redirects.
	}

	if turnErr == nil && !finished {
		if ctx.Err() != nil {
			turnErr = ErrInterrupted
		} else {
			turnErr = ErrStepLimit
		}
	}

	result.Steps = steps
	result.ToolCalls = toolCalls
	result.FinalText = finalText

	if turnErr != nil {
		if r.learning.Enabled && r.skills != nil && len(result.SkillsUsed) > 0 && !errors.Is(turnErr, ErrInterrupted) {
			note := "Run failed: " + turnErr.Error()
			if sk, err := r.skills.RecordFeedback(result.SkillsUsed[0], false, note); err == nil {
				_ = r.store.RecordSkillUse(sk.Name, sessionID, "failed")
				r.emit(opts, Event{Type: EventInfo, SessionID: sessionID, Text: fmt.Sprintf("Skill %q updated to v%d after failure", sk.Name, sk.Version)})
			}
		}
		r.emit(opts, Event{Type: EventError, SessionID: sessionID, Step: steps, Err: turnErr})
		return result, turnErr
	}

	// Learning loop: draft a skill after complex or explicitly successful runs.
	if r.learning.Enabled && !opts.DisableLearn && r.skills != nil && (toolCalls >= r.learning.MinSteps || opts.ForceLearn) {
		sk, derr := r.draftSkill(ctx, input, msgs, toolCalls)
		if derr != nil {
			r.emit(opts, Event{Type: EventInfo, SessionID: sessionID, Text: "skill draft skipped: " + derr.Error()})
		}
		if derr == nil && sk != nil {
			result.DraftedSkill = sk
			r.emit(opts, Event{Type: EventSkillDraft, SessionID: sessionID, Draft: sk})
		}
	}

	// Memory review: after every N turns or at the end of a session.
	if r.memory != nil && r.memoryCfg.Enabled && !opts.NoMemoryNudge && ctx.Err() == nil {
		n := r.bumpNudge(sessionID)
		if n >= r.memoryCfg.NudgeEvery || opts.EndOfSession {
			r.store.SetKV("nudge:"+sessionID, "0")
			recent := msgs
			if len(recent) > 24 {
				recent = recent[len(recent)-24:]
			}
			facts, rerr := r.memory.Review(ctx, r.provider, r.Model(), Transcript(recent, 9000))
			if rerr == nil && len(facts) > 0 {
				result.MemorySaved = facts
				r.emit(opts, Event{Type: EventMemory, SessionID: sessionID, Facts: facts})
			}
		}
	}
	return result, nil
}

// EndSession runs the memory review at the end of a chat session, whatever
// the turn counter says. It returns the facts that were saved. Sessions with
// no messages are ignored. The caller supplies a context with a deadline.
func (r *Runner) EndSession(ctx context.Context, sessionID string) ([]store.Memory, error) {
	if r.memory == nil || !r.memoryCfg.Enabled || sessionID == "" {
		return nil, nil
	}
	recs, err := r.store.ListMessages(sessionID)
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, nil
	}
	msgs := make([]llm.Message, 0, len(recs))
	for _, rec := range recs {
		msgs = append(msgs, rec.Message)
	}
	if len(msgs) > 24 {
		msgs = msgs[len(msgs)-24:]
	}
	r.store.SetKV("nudge:"+sessionID, "0")
	return r.memory.Review(ctx, r.provider, r.Model(), Transcript(msgs, 9000))
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return strings.TrimSpace(string(r[:max])) + "..."
	}
	return s
}

func (r *Runner) buildSystemPrompt(sess *store.Session, skillsBlock string) string {
	var b strings.Builder
	b.WriteString(r.systemPrompt)
	if r.runtime != nil && r.runtime.Sandbox != nil {
		fmt.Fprintf(&b, "\n\nWorkspace root: %s", r.runtime.Sandbox.Workspace())
	}
	if sess != nil && strings.TrimSpace(sess.Summary) != "" {
		b.WriteString("\n\n# Earlier conversation summary\n\n" + strings.TrimSpace(sess.Summary))
	}
	if r.memory != nil {
		if block := r.memory.PromptBlock(); block != "" {
			b.WriteString("\n\n" + block)
		}
	}
	if skillsBlock != "" {
		b.WriteString("\n\n" + skillsBlock)
	}
	return b.String()
}

// requestMessages trims history to the newest maxRequestMessages entries,
// starting at a user message so tool calls never lose their results.
func requestMessages(msgs []llm.Message) []llm.Message {
	if len(msgs) <= maxRequestMessages {
		return llm.CloneMessages(msgs)
	}
	start := len(msgs) - maxRequestMessages
	for start < len(msgs) && msgs[start].Role != llm.RoleUser {
		start++
	}
	if start >= len(msgs) {
		start = len(msgs) - maxRequestMessages
	}
	return llm.CloneMessages(msgs[start:])
}

// ---------------------------------------------------------------------------
// Tool execution and logging
// ---------------------------------------------------------------------------

type toolOutcome struct {
	call    llm.ToolCall
	output  string
	display string
	isErr   bool
	dur     time.Duration
}

func (r *Runner) executeTools(ctx context.Context, sessionID string, step int, calls []llm.ToolCall, opts TurnOptions) []toolOutcome {
	outcomes := make([]toolOutcome, len(calls))
	if len(calls) == 0 {
		return outcomes
	}
	// Announce all calls in order first.
	for _, call := range calls {
		r.emit(opts, Event{Type: EventToolStart, SessionID: sessionID, Step: step, Tool: call.Name, Args: security.Redact(clip(call.Arguments, 600))})
	}
	var wg sync.WaitGroup
	for i, call := range calls {
		wg.Add(1)
		go func(i int, call llm.ToolCall) {
			defer wg.Done()
			outcomes[i] = r.runOneTool(ctx, sessionID, call)
		}(i, call)
	}
	wg.Wait()
	for i := range outcomes {
		out := &outcomes[i]
		_, _ = r.store.AddToolCall(store.ToolCallRecord{
			SessionID:  sessionID,
			Step:       step,
			Name:       out.call.Name,
			Input:      security.Redact(clip(out.call.Arguments, 4000)),
			Output:     security.Redact(clip(out.output, 16000)),
			IsError:    out.isErr,
			DurationMS: out.dur.Milliseconds(),
		})
		r.emit(opts, Event{
			Type: EventToolEnd, SessionID: sessionID, Step: step, Tool: out.call.Name,
			Args: security.Redact(clip(out.call.Arguments, 600)), Output: security.Redact(clip(out.output, 4000)),
			IsError: out.isErr, Duration: out.dur,
		})
	}
	return outcomes
}

func (r *Runner) runOneTool(ctx context.Context, sessionID string, call llm.ToolCall) toolOutcome {
	start := r.now()
	out := toolOutcome{call: call}
	defer func() { out.dur = r.now().Sub(start) }()
	tool, ok := r.registry.Get(call.Name)
	if !ok {
		out.isErr = true
		out.output = fmt.Sprintf("Error: unknown tool %q", call.Name)
		return out
	}
	args := json.RawMessage(strings.TrimSpace(call.Arguments))
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	if !json.Valid(args) {
		out.isErr = true
		out.output = "Error: tool arguments are not valid JSON"
		return out
	}
	tctx := tools.WithSession(ctx, sessionID)
	tctx = context.WithValue(tctx, depthKey{}, r.depth)
	res, err := tool.Run(tctx, args)
	if err != nil {
		out.isErr = true
		out.output = "Error: " + err.Error()
		return out
	}
	out.output = res.Output
	out.display = res.Display
	if out.output == "" {
		out.output = "(no output)"
	}
	return out
}

// ---------------------------------------------------------------------------
// Learning hooks
// ---------------------------------------------------------------------------

func (r *Runner) bumpNudge(sessionID string) int {
	raw, _ := r.store.GetKV("nudge:" + sessionID)
	n, _ := strconv.Atoi(raw)
	n++
	_ = r.store.SetKV("nudge:"+sessionID, strconv.Itoa(n))
	return n
}

func isCorrectionText(input string) bool {
	low := strings.ToLower(strings.TrimSpace(input))
	for _, p := range []string{"no,", "no ", "wrong", "that's wrong", "that is wrong", "not right", "incorrect", "actually", "instead", "you should", "don't ", "do not ", "stop "} {
		if strings.HasPrefix(low, p) {
			return true
		}
	}
	return false
}

// maybeRecordCorrection improves skills used in the previous turn when the
// user's new message reads as a correction.
func (r *Runner) maybeRecordCorrection(sessionID, input string) []string {
	if r.skills == nil || !isCorrectionText(input) {
		return nil
	}
	raw, err := r.store.GetKV("last_skills:" + sessionID)
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	var updated []string
	for _, name := range strings.Split(raw, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if sk, err := r.skills.RecordFeedback(name, false, "Correction: "+input); err == nil {
			updated = append(updated, sk.Name)
			_ = r.store.RecordSkillUse(sk.Name, sessionID, "corrected")
		}
	}
	_ = r.store.DeleteKV("last_skills:" + sessionID)
	return updated
}

// RecordCorrection applies a manual correction (for example from /undo) to the
// skills used in the session's most recent turn.
func (r *Runner) RecordCorrection(sessionID, note string) ([]string, error) {
	if r.skills == nil {
		return nil, nil
	}
	raw, err := r.store.GetKV("last_skills:" + sessionID)
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var updated []string
	for _, name := range strings.Split(raw, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if note != "" && !strings.Contains(strings.ToLower(note), "correction") {
			note = "Correction: " + note
		}
		if sk, err := r.skills.RecordFeedback(name, false, note); err == nil {
			updated = append(updated, sk.Name)
			_ = r.store.RecordSkillUse(sk.Name, sessionID, "corrected")
		}
	}
	_ = r.store.DeleteKV("last_skills:" + sessionID)
	return updated, nil
}

// draftSkill asks the provider for a SKILL.md document and stores it as a
// draft (or as a live skill when learning.auto_accept is on).
func (r *Runner) draftSkill(ctx context.Context, task string, msgs []llm.Message, toolCalls int) (*skills.Skill, error) {
	// Only this turn's messages go into the draft prompt.
	start := len(msgs) - 1
	for start > 0 && !(msgs[start].Role == llm.RoleUser && strings.TrimSpace(msgs[start].Content) == strings.TrimSpace(task)) {
		start--
	}
	turnMsgs := msgs[start:]
	resp, err := r.provider.Chat(ctx, llm.Request{
		Model: r.Model(),
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: SkillDraftPrompt},
			{Role: llm.RoleUser, Content: BuildSkillDraftInput(task, Transcript(turnMsgs, 9000))},
		},
		MaxTokens:   900,
		Temperature: 0.2,
	})
	if err != nil {
		return nil, err
	}
	raw := extractSkillMarkdown(resp.Message.Content)
	if raw == "" || strings.EqualFold(strings.TrimSpace(raw), "NONE") {
		return nil, nil
	}
	sk, err := skills.ParseMarkdown(normalizeDraftName(raw))
	if err != nil {
		return nil, err
	}
	sk.Name = skills.NormalizeName(sk.Name)
	sk.Version = 1
	sk.Reason = fmt.Sprintf("Drafted after a task that used %d tool calls", toolCalls)
	if len(sk.Keywords) == 0 {
		sk.Keywords = deriveKeywords(task, sk.Name)
	}
	if err := skills.Validate(sk); err != nil {
		return nil, err
	}
	note := "Drafted after a task: " + oneLine(task, 80)
	if r.learning.AutoAccept {
		saved, err := r.skills.Save(sk, note)
		if err != nil {
			return nil, err
		}
		return saved, nil
	}
	if _, err := r.skills.GetDraft(sk.Name); err == nil {
		updated, uerr := r.skills.UpdateDraft(sk.Name, sk.Markdown())
		if uerr != nil {
			return nil, uerr
		}
		updated.Reason = sk.Reason
		return updated, nil
	}
	return r.skills.CreateDraft(sk, sk.Reason)
}

// normalizeDraftName rewrites the front matter name line into a valid skill
// name so a model that answers "name: Make Report" still produces a usable
// draft. Strict SKILL.md parsing stays in place for saved files.
func normalizeDraftName(raw string) string {
	lines := strings.Split(raw, "\n")
	inFront := false
	for i, l := range lines {
		trimmed := strings.TrimSpace(l)
		if i == 0 || trimmed == "---" {
			if trimmed == "---" {
				inFront = !inFront
				if !inFront {
					break
				}
			}
			continue
		}
		if !inFront {
			break
		}
		if strings.HasPrefix(strings.ToLower(trimmed), "name:") {
			val := strings.TrimSpace(trimmed[len("name:"):])
			if n := skills.NormalizeName(val); n != "" {
				lines[i] = "name: " + n
			}
		}
	}
	return strings.Join(lines, "\n")
}

func extractSkillMarkdown(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		} else {
			return ""
		}
	}
	if !strings.HasPrefix(s, "---") {
		i := strings.Index(s, "---\n")
		if i < 0 {
			return ""
		}
		s = s[i:]
	}
	if j := strings.LastIndex(s, "\n```"); j >= 0 {
		s = s[:j]
	}
	return strings.TrimSpace(s) + "\n"
}

var keywordStop = map[string]bool{
	"this": true, "that": true, "with": true, "from": true, "into": true, "have": true, "then": true,
	"when": true, "what": true, "your": true, "please": true, "make": true, "sure": true, "file": true,
	"files": true, "using": true, "about": true, "them": true, "they": true, "each": true, "will": true,
	"should": true, "would": true, "could": true, "there": true, "their": true,
}

func deriveKeywords(task, name string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(w string) {
		w = strings.ToLower(strings.TrimSpace(w))
		if len([]rune(w)) < 4 || keywordStop[w] || seen[w] {
			return
		}
		seen[w] = true
		out = append(out, w)
	}
	for _, w := range strings.FieldsFunc(name, func(r rune) bool { return r == '-' || r == '_' }) {
		add(w)
	}
	for _, w := range strings.FieldsFunc(strings.ToLower(task), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		add(w)
	}
	if len(out) > 8 {
		out = out[:8]
	}
	return out
}

// Compress summarizes the session with the configured summarizer, stores the
// summary on the session and trims history to the newest keep messages.
func (r *Runner) Compress(ctx context.Context, sessionID string, keep int) (string, error) {
	sess, err := r.store.GetSession(sessionID)
	if err != nil {
		return "", err
	}
	recs, err := r.store.ListMessages(sessionID)
	if err != nil {
		return "", err
	}
	if len(recs) == 0 {
		return "", nil
	}
	msgs := make([]llm.Message, len(recs))
	for i, rec := range recs {
		msgs[i] = rec.Message
	}
	sum := r.summarizer
	if sum == nil {
		sum = memory.ExtractiveSummarizer{MaxLines: 8}
	}
	part, err := sum.Summarize(ctx, msgs)
	if err != nil {
		return "", err
	}
	summary := strings.TrimSpace(sess.Summary)
	if part != "" {
		if summary != "" {
			summary += "\n" + part
		} else {
			summary = part
		}
	}
	if r := []rune(summary); len(r) > 4000 {
		summary = string(r[len(r)-4000:])
	}
	if err := r.store.SetSessionSummary(sessionID, summary); err != nil {
		return "", err
	}
	if keep < 0 {
		keep = 0
	}
	if _, err := r.store.TrimMessages(sessionID, keep); err != nil {
		return "", err
	}
	return summary, nil
}
