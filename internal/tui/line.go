package tui

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/verkstaddev/trellis/internal/agent"
	"github.com/verkstaddev/trellis/internal/app"
	"github.com/verkstaddev/trellis/internal/security"
)

// HistoryPath returns the input history file for a data directory.
func HistoryPath(dataDir string) string { return filepath.Join(dataDir, "history") }

// LoadHistory reads up to max non-empty lines from the history file.
func LoadHistory(path string, max int) []string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var lines []string
	for _, l := range strings.Split(string(raw), "\n") {
		l = strings.TrimRight(l, "\r")
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	if max > 0 && len(lines) > max {
		lines = lines[len(lines)-max:]
	}
	return lines
}

// AppendHistory adds one line to the history file (0600), skipping empty
// lines and immediate repeats.
func AppendHistory(path, line string) error {
	line = strings.TrimRight(line, "\r\n")
	if strings.TrimSpace(line) == "" {
		return nil
	}
	history := LoadHistory(path, 500)
	if len(history) > 0 && history[len(history)-1] == line {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(line + "\n")
	return err
}

// RunLine runs the line-oriented chat loop. It is used when stdin or stdout is
// not a terminal, for scripts and for tests. Ctrl+C interrupts a running turn.
func RunLine(ctx context.Context, a *app.App, in io.Reader, out io.Writer) error {
	chat := NewChat(a)
	defer func() {
		if msg := chat.EndSession(context.Background()); msg != "" {
			fmt.Fprintln(out, msg)
		}
	}()
	reader := bufio.NewReader(in)
	histPath := HistoryPath(a.Cfg.DataDir)
	fmt.Fprintf(out, "Trellis chat · model %s · session %s\nType /help for commands, /exit to quit.\n", a.Runner.Model(), chat.CurrentSession())
	for {
		if ctx.Err() != nil {
			return nil
		}
		fmt.Fprint(out, "you> ")
		line, err := reader.ReadString('\n')
		if err != nil && strings.TrimSpace(line) == "" {
			if errors.Is(err, io.EOF) {
				fmt.Fprintln(out)
				return nil
			}
			return err
		}
		text := strings.TrimSpace(line)
		if text == "" {
			if errors.Is(err, io.EOF) {
				return nil
			}
			continue
		}
		_ = AppendHistory(histPath, text)
		if IsSlash(text) {
			res := chat.ExecSlash(ctx, text)
			if res.Output != "" {
				fmt.Fprintln(out, res.Output)
			}
			if res.Quit {
				return nil
			}
			if res.Rerun != "" {
				runLineTurn(ctx, chat, reader, out, res.Rerun, false)
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			continue
		}
		runLineTurn(ctx, chat, reader, out, text, false)
		if errors.Is(err, io.EOF) {
			return nil
		}
	}
}

// runLineTurn executes one turn in line mode, wiring Ctrl+C cancellation and
// a terminal approval prompt.
func runLineTurn(parent context.Context, chat *Chat, reader *bufio.Reader, out io.Writer, input string, forceLearn bool) {
	ctx, stop := signal.NotifyContext(parent, os.Interrupt)
	defer stop()
	printer := NewLinePrinter(out)
	approver := security.ApproverFunc(func(ctx context.Context, command string) (bool, error) {
		fmt.Fprintf(out, "\nApprove command? [y/N] %s\n> ", security.Redact(command))
		line, rerr := reader.ReadString('\n')
		if rerr != nil && strings.TrimSpace(line) == "" {
			return false, fmt.Errorf("no answer: %w", rerr)
		}
		ans := strings.ToLower(strings.TrimSpace(line))
		return ans == "y" || ans == "yes", nil
	})
	prevApprover := chat.App.Runtime.SetApprover(approver)
	defer chat.App.Runtime.SetApprover(prevApprover)
	_, err := chat.App.Runner.RunTurn(ctx, chat.CurrentSession(), input, agent.TurnOptions{
		OnEvent:    printer.OnEvent,
		ForceLearn: forceLearn,
	})
	if err != nil && ctx.Err() != nil && !errors.Is(err, agent.ErrInterrupted) {
		fmt.Fprintln(out, "[interrupted]")
	}
}
