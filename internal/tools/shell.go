package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/verkstaddev/trellis/internal/backend"
	"github.com/verkstaddev/trellis/internal/llm"
	"github.com/verkstaddev/trellis/internal/security"
)

type shellTool struct{ rt *Runtime }

func (t *shellTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "shell",
		Description: "Run a shell command through the configured backend. The approval policy may allow, ask or deny the command. Returns the exit code, stdout and stderr.",
		Parameters: objSchema(map[string]any{
			"command":         prop("string", "Shell command to run."),
			"dir":             prop("string", "Working directory inside the workspace. Defaults to the workspace root."),
			"timeout_seconds": prop("integer", "Timeout in seconds. Defaults to the backend timeout."),
		}, "command"),
	}
}

func (t *shellTool) Run(ctx context.Context, args json.RawMessage) (Result, error) {
	var a struct {
		Command        string `json:"command"`
		Dir            string `json:"dir"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return Result{}, err
	}
	if strings.TrimSpace(a.Command) == "" {
		return Result{}, errors.New("command is required")
	}
	if t.rt.Backend == nil {
		return Result{}, ErrNotAvailable
	}
	// Resolve the working directory through the sandbox so the shell cannot be
	// pointed outside the workspace via the dir argument.
	dir := ""
	if strings.TrimSpace(a.Dir) != "" {
		resolved, err := t.rt.resolve(a.Dir)
		if err != nil {
			return Result{}, err
		}
		dir = resolved
	}
	if err := security.Check(ctx, t.rt.Policy, t.rt.Approver(), a.Command); err != nil {
		return Result{}, err
	}
	req := backend.Request{Command: a.Command, Dir: dir}
	if a.TimeoutSeconds > 0 {
		req.Timeout = time.Duration(a.TimeoutSeconds) * time.Second
	}
	res, err := t.rt.Backend.Run(ctx, req)
	if err != nil {
		if errors.Is(err, backend.ErrTimeout) {
			out := formatShellResult(res)
			return Result{}, fmt.Errorf("command timed out: %s", out)
		}
		return Result{}, err
	}
	out := formatShellResult(res)
	max := t.rt.MaxOutput
	if max <= 0 {
		max = 24000
	}
	out = truncate(out, max)
	display := fmt.Sprintf("shell exit %d: %s", res.ExitCode, firstLineOf(a.Command))
	return Result{Output: out, Display: display}, nil
}

func formatShellResult(res backend.Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "exit_code: %d\n", res.ExitCode)
	if res.Stdout != "" {
		b.WriteString("stdout:\n" + strings.TrimRight(res.Stdout, "\n") + "\n")
	}
	if res.Stderr != "" {
		b.WriteString("stderr:\n" + strings.TrimRight(res.Stderr, "\n") + "\n")
	}
	if res.Stdout == "" && res.Stderr == "" {
		b.WriteString("(no output)\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func firstLineOf(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if r := []rune(s); len(r) > 60 {
		return string(r[:60]) + "..."
	}
	return s
}
