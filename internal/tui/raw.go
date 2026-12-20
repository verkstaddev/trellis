package tui

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"

	"github.com/verkstaddev/trellis/internal/agent"
	"github.com/verkstaddev/trellis/internal/app"
	"github.com/verkstaddev/trellis/internal/security"
)

type entryKind int

const (
	entUser entryKind = iota
	entAssistant
	entTool
	entToolOut
	entInfo
	entError
	entSkill
	entMemory
	entSystem
)

type entry struct {
	kind entryKind
	text string
}

type styledLine struct {
	text  string
	style string
}

const (
	ansiReset   = "\x1b[0m"
	ansiBold    = "\x1b[1m"
	ansiDim     = "\x1b[2m"
	ansiInverse = "\x1b[7m"
	ansiRed     = "\x1b[31m"
	ansiGreen   = "\x1b[32m"
	ansiYellow  = "\x1b[33m"
	ansiCyan    = "\x1b[36m"
	ansiGray    = "\x1b[90m"
)

func styleFor(kind entryKind) string {
	switch kind {
	case entUser:
		return ansiBold + ansiCyan
	case entTool:
		return ansiGreen
	case entToolOut:
		return ansiGray
	case entInfo:
		return ansiDim
	case entError:
		return ansiRed
	case entSkill:
		return ansiYellow
	case entMemory:
		return ansiCyan
	default:
		return ""
	}
}

// wrapText wraps text to width runes, keeping explicit newlines and breaking
// long words. It never returns an empty slice.
func wrapText(text string, width int) []string {
	if width < 1 {
		width = 1
	}
	var out []string
	for _, para := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		runes := []rune(para)
		if len(runes) == 0 {
			out = append(out, "")
			continue
		}
		line := make([]rune, 0, width)
		for len(runes) > 0 {
			// Take one word plus trailing spaces.
			i := 0
			for i < len(runes) && runes[i] != ' ' {
				i++
			}
			word := runes[:i]
			space := 0
			for i+space < len(runes) && runes[i+space] == ' ' {
				space++
			}
			// Hard-break words longer than width.
			for len(word) > width {
				if len(line) > 0 {
					out = append(out, string(line))
					line = line[:0]
				}
				out = append(out, string(word[:width]))
				word = word[width:]
			}
			if len(line)+len(word) > width && len(line) > 0 {
				out = append(out, string(line))
				line = line[:0]
			}
			line = append(line, word...)
			if len(line) < width {
				n := space
				if len(line)+n > width {
					n = width - len(line)
				}
				for k := 0; k < n; k++ {
					line = append(line, ' ')
				}
				runes = runes[i+space:]
				if n < space {
					// Spaces overflowed; continue on a fresh line.
					out = append(out, string(line))
					line = line[:0]
				}
			} else {
				runes = runes[i+space:]
			}
			if len(runes) == 0 {
				break
			}
		}
		out = append(out, strings.TrimRight(string(line), " "))
	}
	if len(out) == 0 {
		out = []string{""}
	}
	return out
}

// wrapInput wraps the editor text to width and maps the cursor position.
func wrapInput(text string, cursor, width int) (lines []string, cursorLine, cursorCol int) {
	if width < 1 {
		width = 1
	}
	runes := []rune(text)
	if cursor < 0 {
		cursor = 0
	}
	if cursor > len(runes) {
		cursor = len(runes)
	}
	cur := ""
	found := false
	for i := 0; i <= len(runes); i++ {
		if i == cursor && !found {
			cursorLine = len(lines)
			cursorCol = len([]rune(cur))
			found = true
		}
		if i == len(runes) {
			break
		}
		r := runes[i]
		if r == '\n' {
			lines = append(lines, cur)
			cur = ""
			continue
		}
		if len([]rune(cur)) >= width {
			lines = append(lines, cur)
			cur = ""
		}
		cur += string(r)
	}
	lines = append(lines, cur)
	if !found {
		cursorLine = len(lines) - 1
		cursorCol = len([]rune(cur))
	}
	return lines, cursorLine, cursorCol
}

type screenInput struct {
	width, height int
	header        string
	entries       []entry
	input         string
	cursor        int
	popup         []SlashCommand
	approval      string
	status        string
	debug         bool // plain mode for tests: no ANSI styles
}

const inputPrompt = "you> "

// composeScreen lays out the full screen and returns styled lines plus the
// cursor row and column (0-based).
func composeScreen(in screenInput) ([]styledLine, int, int) {
	w, h := in.width, in.height
	if w < 20 {
		w = 20
	}
	if h < 8 {
		h = 8
	}
	rows := make([]styledLine, h)

	// Header.
	rows[0] = styledLine{text: padLine(in.header, w), style: ansiInverse}

	// Input lines and cursor.
	input, cLine, cCol := wrapInput(in.input, in.cursor, w-4)
	maxInput := 5
	startLine := 0
	if len(input) > maxInput {
		startLine = cLine - maxInput/2
		if startLine < 0 {
			startLine = 0
		}
		if startLine+maxInput > len(input) {
			startLine = len(input) - maxInput
		}
	}
	visInput := input[startLine:]
	if len(visInput) > maxInput {
		visInput = visInput[:maxInput]
	}

	popup := in.popup
	if len(popup) > 4 {
		popup = popup[:4]
	}
	approvalRows := 0
	if in.approval != "" {
		approvalRows = 1
	}
	// Header (1 row) and status (1 row) are fixed; everything else must fit
	// in body. Keep one transcript row, the approval bar and at least one
	// input row, then give what is left to the popup and extra input rows.
	// This keeps every index inside rows on very small terminals.
	body := h - 2
	if body < 1 {
		body = 1
	}
	maxPopup := body - approvalRows - 2
	if maxPopup < 0 {
		maxPopup = 0
	}
	if len(popup) > maxPopup {
		popup = popup[:maxPopup]
	}
	maxIn := body - approvalRows - len(popup) - 1
	if maxIn < 1 {
		maxIn = 1
	}
	if len(visInput) > maxIn {
		if cLine >= startLine+maxIn {
			startLine = cLine - maxIn + 1
			if startLine < 0 {
				startLine = 0
			}
		}
		visInput = input[startLine:]
		if len(visInput) > maxIn {
			visInput = visInput[:maxIn]
		}
	}
	avail := body - approvalRows - len(popup) - len(visInput)
	if avail < 0 {
		// Extremely small screens: drop input rows rather than overflow.
		keep := len(visInput) + avail
		if keep < 0 {
			keep = 0
		}
		visInput = visInput[:keep]
		avail = 0
	}

	// Transcript, wrapped and anchored at the bottom.
	var tlines []styledLine
	for _, e := range in.entries {
		st := styleFor(e.kind)
		if in.debug {
			st = ""
		}
		for _, l := range wrapText(e.text, w) {
			tlines = append(tlines, styledLine{text: l, style: st})
		}
	}
	if len(tlines) > avail {
		tlines = tlines[len(tlines)-avail:]
	}
	row := 1
	blank := avail - len(tlines)
	for i := 0; i < blank; i++ {
		rows[row] = styledLine{text: ""}
		row++
	}
	for _, l := range tlines {
		l.text = padLine(truncateRunes(l.text, w), w)
		rows[row] = l
		row++
	}

	// Approval bar.
	if in.approval != "" {
		style := ansiBold + ansiYellow
		if in.debug {
			style = ""
		}
		rows[row] = styledLine{text: padLine(truncateRunes(in.approval, w), w), style: style}
		row++
	}

	// Autocomplete popup.
	for i, cmd := range popup {
		label := cmd.Name
		if cmd.Args != "" {
			label += " " + cmd.Args
		}
		line := fmt.Sprintf("  %-16s %s", label, cmd.Summary)
		style := ansiDim
		if i == 0 {
			style = ansiBold + ansiGreen
		}
		if in.debug {
			style = ""
		}
		rows[row] = styledLine{text: padLine(truncateRunes(line, w), w), style: style}
		row++
	}

	// Input lines.
	for i, l := range visInput {
		prompt := "  > "
		if startLine+i == 0 {
			prompt = inputPrompt
		}
		rows[row] = styledLine{text: padLine(prompt+truncateRunes(l, w-4), w)}
		row++
	}

	// Status line.
	status := in.status
	if in.debug {
		rows[h-1] = styledLine{text: padLine(truncateRunes(status, w), w)}
	} else {
		rows[h-1] = styledLine{text: padLine(truncateRunes(status, w), w), style: ansiDim}
	}

	cursorLine := cLine - startLine
	if cursorLine < 0 {
		cursorLine = 0
	}
	if len(visInput) > 0 && cursorLine >= len(visInput) {
		cursorLine = len(visInput) - 1
	}
	cursorRow := 1 + avail + approvalRows + len(popup) + cursorLine
	cursorCol := 4 + cCol
	if cursorRow >= h-1 {
		cursorRow = h - 2
	}
	if cursorRow < 1 {
		cursorRow = 1
	}
	return rows, cursorRow, cursorCol
}

func padLine(s string, w int) string {
	n := len([]rune(s))
	if n >= w {
		return truncateRunes(s, w)
	}
	return s + strings.Repeat(" ", w-n)
}

func truncateRunes(s string, w int) string {
	if w <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= w {
		return s
	}
	if w == 1 {
		return string(r[:1])
	}
	return string(r[:w-1]) + "…"
}

type approvalReq struct {
	command string
	resp    chan bool
}

type rawUI struct {
	chat     *Chat
	in       *os.File
	out      *os.File
	histPath string
	history  []string

	ed *Editor

	mu         sync.Mutex
	entries    []entry
	running    bool
	step       int
	streamOpen bool
	approval   *approvalReq
	spinner    int

	ctx      context.Context
	signal   func()
	keys     chan []byte
	redraw   chan struct{}
	apprCh   chan approvalReq
	redirect chan string

	cancel context.CancelFunc
	done   chan struct{}
	quit   bool
}

func (r *rawUI) addEntryLocked(kind entryKind, text string) {
	r.entries = append(r.entries, entry{kind: kind, text: text})
	r.streamOpen = false
}

func (r *rawUI) addEntry(kind entryKind, text string) {
	r.mu.Lock()
	r.addEntryLocked(kind, text)
	r.mu.Unlock()
	r.signal()
}

func (r *rawUI) onEvent(ev agent.Event) {
	r.mu.Lock()
	switch ev.Type {
	case agent.EventStep:
		r.step = ev.Step
		r.streamOpen = false
	case agent.EventTextDelta:
		if ev.Text == "" {
			break
		}
		n := len(r.entries)
		if r.streamOpen && n > 0 && r.entries[n-1].kind == entAssistant {
			r.entries[n-1].text += ev.Text
		} else {
			r.entries = append(r.entries, entry{kind: entAssistant, text: ev.Text})
			r.streamOpen = true
		}
	case agent.EventText:
		if ev.Text == "" {
			break
		}
		n := len(r.entries)
		if r.streamOpen && n > 0 && r.entries[n-1].kind == entAssistant {
			// Deltas already built this entry; the final text is the same.
			r.entries[n-1].text = ev.Text
		} else {
			r.entries = append(r.entries, entry{kind: entAssistant, text: ev.Text})
		}
		r.streamOpen = false
	case agent.EventToolStart:
		r.addEntryLocked(entTool, "● "+ev.Tool+" "+ev.Args)
	case agent.EventToolEnd:
		kind := entToolOut
		if ev.IsError {
			kind = entError
		}
		r.addEntryLocked(kind, "  ↳ "+strings.ReplaceAll(outputLines(ev.Output, 14, 2000), "\n", "\n    "))
	case agent.EventInfo:
		r.addEntryLocked(entInfo, "· "+ev.Text)
	case agent.EventSkillDraft:
		if ev.Draft != nil {
			r.addEntryLocked(entSkill, FormatSkillDraft(ev.Draft.Name, ev.Draft.Description, ev.Draft.Keywords, ev.Draft.Reason, true))
		}
	case agent.EventMemory:
		var b strings.Builder
		for _, f := range ev.Facts {
			fmt.Fprintf(&b, "· saved %s/%s: %s\n", f.Kind, f.Key, f.Content)
		}
		r.addEntryLocked(entMemory, strings.TrimRight(b.String(), "\n"))
	case agent.EventError:
		if ev.Err != nil {
			if strings.Contains(ev.Err.Error(), "interrupted") {
				r.addEntryLocked(entInfo, "· interrupted")
			} else {
				r.addEntryLocked(entError, "error: "+ev.Err.Error())
			}
		}
	}
	r.mu.Unlock()
	r.signal()
}

func (r *rawUI) startTurn(text string) {
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return
	}
	r.running = true
	r.streamOpen = false
	r.mu.Unlock()
	tctx, cancel := context.WithCancel(r.ctx)
	done := make(chan struct{})
	r.mu.Lock()
	r.cancel = cancel
	r.done = done
	r.mu.Unlock()
	go func() {
		defer close(done)
		approver := security.ApproverFunc(func(ctx context.Context, command string) (bool, error) {
			req := approvalReq{command: command, resp: make(chan bool, 1)}
			select {
			case r.apprCh <- req:
			case <-ctx.Done():
				return false, ctx.Err()
			}
			select {
			case ok := <-req.resp:
				return ok, nil
			case <-ctx.Done():
				return false, ctx.Err()
			}
		})
		prevApprover := r.chat.App.Runtime.SetApprover(approver)
		_, _ = r.chat.App.Runner.RunTurn(tctx, r.chat.CurrentSession(), text, agent.TurnOptions{
			OnEvent:  r.onEvent,
			Redirect: r.redirect,
		})
		r.chat.App.Runtime.SetApprover(prevApprover)
		cancel()
		// Drop redirects typed after the turn finished so they cannot leak into
		// the next turn.
	drain:
		for {
			select {
			case <-r.redirect:
			default:
				break drain
			}
		}
		r.mu.Lock()
		r.running = false
		r.cancel = nil
		r.done = nil
		r.approval = nil
		r.mu.Unlock()
		r.signal()
	}()
}

// stopTurn cancels a running turn and waits for it to finish so the session
// store is not closed or reviewed while the turn still uses it.
func (r *rawUI) stopTurn() {
	r.mu.Lock()
	cancel, done := r.cancel, r.done
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
	}
}

func (r *rawUI) respondApproval(ok bool) {
	r.mu.Lock()
	req := r.approval
	r.approval = nil
	r.mu.Unlock()
	if req != nil {
		select {
		case req.resp <- ok:
		default:
		}
	}
	r.signal()
}

func (r *rawUI) currentStatus() (status, approval string, running bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	running = r.running
	if r.approval != nil {
		approval = "Approve command? [y] allow  [n] deny: " + security.Redact(clipPlain(r.approval.command, 300))
		status = "waiting for approval"
		return
	}
	if r.running {
		frames := []string{"|", "/", "-", "\\"}
		status = fmt.Sprintf("%s working (step %d) · Ctrl+C interrupts · type + Enter redirects", frames[r.spinner%len(frames)], r.step)
		return
	}
	status = "Enter send · Ctrl+J / Alt+Enter newline · Tab complete · Up/Down history · Ctrl+C clear · Ctrl+D quit"
	return
}

func clipPlain(s string, max int) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > max {
		return string(r[:max]) + "..."
	}
	return string(r)
}

func (r *rawUI) draw() {
	width, height, err := term.GetSize(int(r.out.Fd()))
	if err != nil || width <= 0 || height <= 0 {
		width, height = 80, 24
	}
	r.mu.Lock()
	entries := append([]entry(nil), r.entries...)
	input := r.ed.Value()
	cursor := r.ed.Cursor()
	r.mu.Unlock()
	status, approval, running := r.currentStatus()
	var popup []SlashCommand
	if !running && approval == "" {
		if prefix := SlashPrefix(input); prefix != "" {
			popup = MatchCommands(prefix)
		}
	}
	header := fmt.Sprintf(" Trellis · %s/%s · session %s ", r.chat.App.Runner.ProviderName(), r.chat.App.Runner.Model(), r.chat.CurrentSession())
	rows, curRow, curCol := composeScreen(screenInput{
		width: width, height: height, header: header, entries: entries,
		input: input, cursor: cursor, popup: popup, approval: approval, status: status,
	})
	var b strings.Builder
	b.WriteString("\x1b[H")
	for i, row := range rows {
		b.WriteString("\x1b[K")
		if row.style != "" && row.text != "" {
			b.WriteString(row.style)
			b.WriteString(truncateRunes(row.text, width))
			b.WriteString(ansiReset)
		} else {
			b.WriteString(truncateRunes(row.text, width))
		}
		if i < len(rows)-1 {
			b.WriteString("\r\n")
		}
	}
	fmt.Fprintf(&b, "\x1b[%d;%dH\x1b[?25h", curRow+1, curCol+1)
	_, _ = io.WriteString(r.out, b.String())
}

func (r *rawUI) handleKey(k Key) {
	if r.quit {
		return
	}
	r.mu.Lock()
	approving := r.approval != nil
	running := r.running
	r.mu.Unlock()

	if approving {
		switch k.Type {
		case KeyRune:
			switch k.Rune {
			case 'y', 'Y':
				r.respondApproval(true)
			case 'n', 'N', 'q', 'Q':
				r.respondApproval(false)
			}
		case KeyCtrlC:
			// Ctrl+C while an approval is pending cancels the whole turn, not
			// just this command, so the model cannot ask again.
			r.mu.Lock()
			cancel := r.cancel
			r.mu.Unlock()
			if cancel != nil {
				cancel()
			}
			r.respondApproval(false)
		}
		return
	}

	switch k.Type {
	case KeyCtrlC:
		if running {
			r.mu.Lock()
			cancel := r.cancel
			r.mu.Unlock()
			if cancel != nil {
				cancel()
			}
			return
		}
		r.ed.Clear()
	case KeyCtrlD:
		if !running && r.ed.Value() == "" {
			r.quit = true
		}
	case KeyCtrlL:
		_, _ = io.WriteString(r.out, "\x1b[2J\x1b[H")
	case KeyTab:
		completed, _, ok := CompleteSlash(r.ed.Value())
		if ok {
			r.ed.SetValue(completed)
		}
	case KeyEsc:
		// Nothing to cancel while idle; Esc closes the autocomplete view by
		// clearing a bare slash word.
		if !running && SlashPrefix(r.ed.Value()) != "" {
			r.ed.Clear()
		}
	case KeyEnter:
		text := strings.TrimSpace(r.ed.Value())
		if text == "" {
			return
		}
		if running {
			r.ed.Clear()
			r.addEntry(entUser, "you (redirect)> "+text)
			select {
			case r.redirect <- text:
			default:
			}
			return
		}
		r.ed.Clear()
		_ = AppendHistory(r.histPath, text)
		if IsSlash(text) && !strings.Contains(text, "\n") {
			res := r.chat.ExecSlash(r.ctx, text)
			if res.Output != "" {
				r.addEntry(entSystem, res.Output)
			}
			if res.Quit {
				r.quit = true
				return
			}
			if res.Rerun != "" {
				r.addEntry(entUser, "you> "+res.Rerun)
				r.startTurn(res.Rerun)
			}
			return
		}
		r.addEntry(entUser, "you> "+text)
		r.startTurn(text)
	default:
		r.ed.Handle(k)
	}
	r.signal()
}

// RunRaw runs the full-screen terminal UI. It requires a terminal on both
// stdin and stdout; otherwise it falls back to RunLine.
func RunRaw(ctx context.Context, a *app.App) error {
	inFd, outFd := int(os.Stdin.Fd()), int(os.Stdout.Fd())
	if !term.IsTerminal(inFd) || !term.IsTerminal(outFd) {
		return RunLine(ctx, a, os.Stdin, os.Stdout)
	}
	oldState, err := term.MakeRaw(inFd)
	if err != nil {
		return fmt.Errorf("enter raw mode: %w", err)
	}
	defer term.Restore(inFd, oldState)
	// Alternate screen, bracketed paste, hide cursor until first draw.
	_, _ = io.WriteString(os.Stdout, "\x1b[?1049h\x1b[?2004h\x1b[?25l")
	defer func() {
		_, _ = io.WriteString(os.Stdout, ansiReset+"\x1b[?25h\x1b[?2004l\x1b[?1049l")
	}()

	chat := NewChat(a)
	defer func() { _ = chat.EndSession(context.Background()) }()
	histPath := HistoryPath(a.Cfg.DataDir)
	history := LoadHistory(histPath, 200)
	r := &rawUI{
		chat: chat, in: os.Stdin, out: os.Stdout, histPath: histPath, history: history,
		ed:       NewEditor(history),
		ctx:      ctx,
		signal:   func() {},
		keys:     make(chan []byte, 8),
		redraw:   make(chan struct{}, 1),
		apprCh:   make(chan approvalReq, 1),
		redirect: make(chan string, 4),
	}
	r.signal = func() {
		select {
		case r.redraw <- struct{}{}:
		default:
		}
	}
	r.addEntry(entSystem, fmt.Sprintf("Trellis chat · model %s · session %s\nType /help for commands. Enter sends, Ctrl+J adds a line, Tab completes.", a.Runner.Model(), chat.CurrentSession()))

	// Reader goroutine: raw terminal bytes to the key channel.
	go func() {
		buf := make([]byte, 512)
		for {
			n, rerr := os.Stdin.Read(buf)
			if n > 0 {
				data := make([]byte, n)
				copy(data, buf[:n])
				select {
				case r.keys <- data:
				case <-ctx.Done():
					return
				}
			}
			if rerr != nil {
				close(r.keys)
				return
			}
		}
	}()

	ticker := time.NewTicker(120 * time.Millisecond)
	defer ticker.Stop()
	r.draw()
	for {
		select {
		case <-ctx.Done():
			r.stopTurn()
			return nil
		case data, ok := <-r.keys:
			if !ok {
				r.stopTurn()
				return nil
			}
			for _, k := range ParseKeys(data) {
				r.handleKey(k)
				if r.quit {
					r.stopTurn()
					return nil
				}
			}
			r.draw()
		case req := <-r.apprCh:
			r.mu.Lock()
			r.approval = &req
			r.mu.Unlock()
			r.draw()
		case <-r.redraw:
			r.draw()
		case <-ticker.C:
			r.mu.Lock()
			run := r.running
			if run {
				r.spinner++
			}
			r.mu.Unlock()
			if run {
				r.draw()
			}
		}
	}
}
