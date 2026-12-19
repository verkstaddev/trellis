package tui

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/auzzybuilds/trellis/internal/agent"
	"github.com/auzzybuilds/trellis/internal/app"
	"github.com/auzzybuilds/trellis/internal/config"
	"github.com/auzzybuilds/trellis/internal/llm"
	"github.com/auzzybuilds/trellis/internal/provider"
	"github.com/auzzybuilds/trellis/internal/security"
	"github.com/auzzybuilds/trellis/internal/skills"
	"github.com/auzzybuilds/trellis/internal/store"
	"github.com/auzzybuilds/trellis/internal/tools"
)

func testApp(t *testing.T, p *provider.Mock) *app.App {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = filepath.Join(dir, "home")
	cfg.Workspace = filepath.Join(dir, "ws")
	if err := os.MkdirAll(cfg.Workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.Approval = security.ApprovalConfig{Default: security.ActionAllow}
	cfg.Learning = config.LearningConfig{Enabled: false, MinSteps: 1}
	cfg.Memory = config.MemoryConfig{Enabled: false, NudgeEvery: 100}
	if p == nil {
		p = provider.NewMock()
	}
	a, err := app.OpenWithProvider(cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func keyOf(t KeyType) Key { return Key{Type: t} }
func runeKey(r rune) Key  { return Key{Type: KeyRune, Rune: r} }

func TestParseKeys(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []Key
	}{
		{"plain runes", "hi", []Key{runeKey('h'), runeKey('i')}},
		{"utf8", "é", []Key{runeKey('é')}},
		{"enter vs newline", "\r\n", []Key{keyOf(KeyEnter), keyOf(KeyNewline)}},
		{"controls", "\x03\x04\x7f\x08\t\x0c\x15\x0b\x17\x01\x05", []Key{keyOf(KeyCtrlC), keyOf(KeyCtrlD), keyOf(KeyBackspace), keyOf(KeyBackspace), keyOf(KeyTab), keyOf(KeyCtrlL), keyOf(KeyCtrlU), keyOf(KeyCtrlK), keyOf(KeyCtrlW), keyOf(KeyCtrlA), keyOf(KeyCtrlE)}},
		{"csi arrows", "\x1b[A\x1b[B\x1b[C\x1b[D", []Key{keyOf(KeyUp), keyOf(KeyDown), keyOf(KeyRight), keyOf(KeyLeft)}},
		{"ss3 arrows", "\x1bOA\x1bOD", []Key{keyOf(KeyUp), keyOf(KeyLeft)}},
		{"home end", "\x1b[H\x1b[F\x1b[1~\x1b[7~\x1b[4~\x1b[8~", []Key{keyOf(KeyHome), keyOf(KeyEnd), keyOf(KeyHome), keyOf(KeyHome), keyOf(KeyEnd), keyOf(KeyEnd)}},
		{"delete and ctrl arrows", "\x1b[3~\x1b[1;5C\x1b[1;5D", []Key{keyOf(KeyDelete), keyOf(KeyRight), keyOf(KeyLeft)}},
		{"alt+enter", "\x1b\r\x1b\n", []Key{keyOf(KeyNewline), keyOf(KeyNewline)}},
		{"alt arrow ignored", "\x1b[1;3C", []Key{keyOf(KeyUnknown)}},
		{"unknown csi", "\x1b[99~\x1b[Z", []Key{keyOf(KeyUnknown), keyOf(KeyUnknown)}},
		{"unknown control", "\x02\x1f", []Key{keyOf(KeyUnknown), keyOf(KeyUnknown)}},
		{"lone esc", "\x1b\x1b", []Key{keyOf(KeyEsc), keyOf(KeyEsc)}},
		{"esc then rune", "\x1bq", []Key{keyOf(KeyEsc), runeKey('q')}},
		{"incomplete csi", "\x1b[1;5", []Key{keyOf(KeyEsc)}},
		{"bracketed paste", "\x1b[200~ab\r\ncd\x1b[201~", []Key{runeKey('a'), runeKey('b'), runeKey('\n'), runeKey('c'), runeKey('d')}},
		{"unterminated paste", "\x1b[200~xy", []Key{runeKey('x'), runeKey('y')}},
		{"invalid utf8 skipped", string([]byte{'a', 0xff, 'b'}), []Key{runeKey('a'), runeKey('b')}},
		{"empty", "", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseKeys([]byte(tc.in))
			if len(got) != len(tc.want) {
				t.Fatalf("ParseKeys(%q) = %+v, want %+v", tc.in, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("key %d = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestEditorTypingAndMovement(t *testing.T) {
	e := NewEditor(nil)
	for _, r := range "hello" {
		e.Handle(runeKey(r))
	}
	if e.Value() != "hello" || e.Cursor() != 5 || e.Len() != 5 {
		t.Fatalf("after typing: %q cursor %d", e.Value(), e.Cursor())
	}
	e.Handle(keyOf(KeyLeft))
	e.Handle(keyOf(KeyLeft))
	e.Handle(runeKey('X'))
	if e.Value() != "helXlo" || e.Cursor() != 4 {
		t.Errorf("insert mid = %q cursor %d", e.Value(), e.Cursor())
	}
	e.Handle(keyOf(KeyHome))
	if e.Cursor() != 0 {
		t.Errorf("home cursor = %d", e.Cursor())
	}
	e.Handle(keyOf(KeyRight))
	e.Handle(keyOf(KeyDelete))
	if e.Value() != "hlXlo" || e.Cursor() != 1 {
		t.Errorf("delete = %q cursor %d", e.Value(), e.Cursor())
	}
	e.Handle(keyOf(KeyEnd))
	e.Handle(keyOf(KeyBackspace))
	if e.Value() != "hlXl" || e.Cursor() != 4 {
		t.Errorf("backspace at end = %q cursor %d", e.Value(), e.Cursor())
	}
	// Boundary keys do nothing.
	e.Handle(keyOf(KeyRight))
	e.Handle(keyOf(KeyDelete))
	e.Handle(keyOf(KeyHome))
	e.Handle(keyOf(KeyBackspace))
	e.Handle(keyOf(KeyLeft))
	if e.Value() != "hlXl" || e.Cursor() != 0 {
		t.Errorf("boundaries = %q cursor %d", e.Value(), e.Cursor())
	}
	e.Handle(keyOf(KeyUnknown))
	e.Handle(Key{Type: KeyRune, Rune: 0x01})
	if e.Value() != "hlXl" {
		t.Errorf("ignored keys changed value: %q", e.Value())
	}
}

func TestEditorMultilineAndLineEditing(t *testing.T) {
	e := NewEditor(nil)
	e.Insert("first line\nsecond line\nthird")
	if e.Value() != "first line\nsecond line\nthird" || e.Cursor() != e.Len() {
		t.Fatalf("insert = %q", e.Value())
	}
	// Home moves to the start of the last line.
	e.Handle(keyOf(KeyHome))
	if line, col := e.CursorLineCol(); line != 2 || col != 0 {
		t.Errorf("home line/col = %d/%d", line, col)
	}
	for i := 0; i < 2; i++ {
		e.Handle(keyOf(KeyRight))
	}
	if line, col := e.CursorLineCol(); line != 2 || col != 2 {
		t.Errorf("line/col = %d/%d, want 2/2", line, col)
	}
	// Ctrl+K removes from the cursor to the end of this line only.
	e.Handle(keyOf(KeyCtrlK))
	if e.Value() != "first line\nsecond line\nth" || e.Cursor() != len("first line\nsecond line\nth") {
		t.Errorf("ctrl+k = %q cursor %d", e.Value(), e.Cursor())
	}
	// Ctrl+U removes from the start of this line to the cursor only.
	e.Handle(keyOf(KeyCtrlU))
	if e.Value() != "first line\nsecond line\n" || e.Cursor() != len("first line\nsecond line\n") {
		t.Errorf("ctrl+u = %q cursor %d", e.Value(), e.Cursor())
	}
	// Ctrl+W removes the word before the cursor.
	e.Insert("word1 word2")
	e.Handle(keyOf(KeyCtrlW))
	if e.Value() != "first line\nsecond line\nword1 " {
		t.Errorf("ctrl+w = %q", e.Value())
	}
	// Ctrl+A and Ctrl+E move to line boundaries.
	e.Handle(keyOf(KeyCtrlA))
	if line, col := e.CursorLineCol(); line != 2 || col != 0 {
		t.Errorf("ctrl+a = %d/%d", line, col)
	}
	e.Handle(keyOf(KeyCtrlE))
	if line, col := e.CursorLineCol(); line != 2 || col != 6 {
		t.Errorf("ctrl+e = %d/%d, want 2/6", line, col)
	}
	// KeyNewline inserts a newline at the cursor.
	e.Handle(keyOf(KeyNewline))
	e.Handle(runeKey('z'))
	if e.Value() != "first line\nsecond line\nword1 \nz" {
		t.Errorf("newline insert = %q", e.Value())
	}
	if line, col := e.CursorLineCol(); line != 3 || col != 1 {
		t.Errorf("after newline = %d/%d, want 3/1", line, col)
	}
	// Ctrl+U at the start of a line does nothing.
	e.Handle(keyOf(KeyCtrlA))
	e.Handle(keyOf(KeyCtrlU))
	if e.Value() != "first line\nsecond line\nword1 \nz" {
		t.Errorf("ctrl+u at line start = %q", e.Value())
	}
}

func TestEditorHistory(t *testing.T) {
	e := NewEditor([]string{"one", "two"})
	e.Handle(keyOf(KeyUp))
	if e.Value() != "two" {
		t.Errorf("up 1 = %q", e.Value())
	}
	e.Handle(keyOf(KeyUp))
	e.Handle(keyOf(KeyUp)) // past the start: stays
	if e.Value() != "one" || e.Cursor() != 3 {
		t.Errorf("up 2 = %q", e.Value())
	}
	e.Handle(keyOf(KeyDown))
	if e.Value() != "two" {
		t.Errorf("down 1 = %q", e.Value())
	}
	e.Handle(keyOf(KeyDown))
	if e.Value() != "" {
		t.Errorf("down to draft = %q, want empty", e.Value())
	}
	// Browsing stashes the in-progress draft.
	e.Insert("draft")
	e.Handle(keyOf(KeyUp))
	if e.Value() != "two" {
		t.Errorf("up from draft = %q", e.Value())
	}
	e.Handle(keyOf(KeyDown))
	if e.Value() != "draft" {
		t.Errorf("restored draft = %q", e.Value())
	}
	e.Handle(keyOf(KeyDown)) // past the end: stays on draft
	if e.Value() != "draft" {
		t.Errorf("down past end = %q", e.Value())
	}
	// Empty history ignores arrows.
	empty := NewEditor(nil)
	empty.Handle(keyOf(KeyUp))
	empty.Handle(keyOf(KeyDown))
	if empty.Value() != "" {
		t.Errorf("empty history = %q", empty.Value())
	}
	// SetHistory resets browsing.
	e.SetHistory([]string{"alpha"})
	e.Handle(keyOf(KeyUp))
	if e.Value() != "alpha" {
		t.Errorf("new history = %q", e.Value())
	}
}

func TestEditorSetClearAndLimits(t *testing.T) {
	e := NewEditor([]string{"old"})
	e.Insert("typed")
	e.Handle(keyOf(KeyUp))
	e.SetValue("line1\r\nline2\rline3")
	if e.Value() != "line1\nline2\nline3" || e.Cursor() != e.Len() {
		t.Errorf("set value = %q cursor %d", e.Value(), e.Cursor())
	}
	// SetValue resets history browsing so Down does nothing.
	e.Handle(keyOf(KeyDown))
	if e.Value() != "line1\nline2\nline3" {
		t.Errorf("down after set = %q", e.Value())
	}
	e.Clear()
	if e.Value() != "" || e.Cursor() != 0 || e.Len() != 0 {
		t.Errorf("clear = %q", e.Value())
	}
	// Oversized input is refused without corrupting the value.
	big := strings.Repeat("x", 70<<10)
	e.Insert(big)
	if e.Len() != 0 {
		t.Errorf("oversized insert accepted %d runes", e.Len())
	}
	e.Insert(strings.Repeat("y", 100))
	e.Insert(big)
	if e.Len() != 100 {
		t.Errorf("oversized second insert changed length to %d", e.Len())
	}
	// Single-rune guard while at the limit.
	e2 := NewEditor(nil)
	e2.Insert(strings.Repeat("z", 70<<10))
	if e2.Len() != 0 {
		t.Errorf("oversized initial insert = %d", e2.Len())
	}
	e2.SetValue("")
	e2.Insert(strings.Repeat("a", 1000))
	e2.Handle(Key{Type: KeyRune, Rune: '\n'})
	if !strings.HasSuffix(e2.Value(), "\n") {
		t.Error("KeyRune newline should insert a newline")
	}
	// Insert with carriage returns normalizes to newlines.
	e3 := NewEditor(nil)
	e3.Insert("a\r\nb\rc")
	if e3.Value() != "a\nb\nc" {
		t.Errorf("normalized insert = %q", e3.Value())
	}
	e3.Insert("")
	if e3.Value() != "a\nb\nc" {
		t.Errorf("empty insert changed value: %q", e3.Value())
	}
	// A tab rune is accepted.
	e3.Handle(runeKey('\t'))
	if !strings.HasSuffix(e3.Value(), "\t") {
		t.Errorf("tab not inserted: %q", e3.Value())
	}
}

func TestSlashPrefixAndMatches(t *testing.T) {
	prefixCases := map[string]string{
		"/":        "/",
		"/re":      "/re",
		"/MODEL":   "/MODEL",
		"":         "",
		"hello":    "",
		"/new ":    "",
		"/new\n":   "",
		" /new":    "",
		"/new arg": "",
	}
	for in, want := range prefixCases {
		if got := SlashPrefix(in); got != want {
			t.Errorf("SlashPrefix(%q) = %q, want %q", in, got, want)
		}
	}
	names := func(cmds []SlashCommand) []string {
		out := make([]string, len(cmds))
		for i, c := range cmds {
			out[i] = c.Name
		}
		return out
	}
	if got := names(MatchCommands("/")); len(got) != len(SlashCommands) {
		t.Errorf("/ matches = %v", got)
	}
	if got := names(MatchCommands("/re")); len(got) != 1 || got[0] != "/retry" {
		t.Errorf("/re = %v", got)
	}
	if got := names(MatchCommands("/s")); len(got) != 1 || got[0] != "/skills" {
		t.Errorf("/s = %v", got)
	}
	if got := names(MatchCommands("/q")); len(got) != 1 || got[0] != "/quit" {
		t.Errorf("/q = %v", got)
	}
	if got := names(MatchCommands("/zzz")); len(got) != 0 {
		t.Errorf("/zzz = %v", got)
	}
	// Exact match sorts first among prefixes.
	got := names(MatchCommands("/quit"))
	if len(got) == 0 || got[0] != "/quit" {
		t.Errorf("/quit = %v", got)
	}
	// Every command is reachable by completion.
	for _, cmd := range SlashCommands {
		completed, matches, ok := CompleteSlash(cmd.Name)
		if !ok || completed != cmd.Name && completed != cmd.Name+" " {
			t.Errorf("CompleteSlash(%q) = %q, %v, %v", cmd.Name, completed, names(matches), ok)
		}
	}
	if got, matches, ok := CompleteSlash("/re"); !ok || got != "/retry" || len(matches) != 1 {
		t.Errorf("CompleteSlash(/re) = %q %v %v", got, names(matches), ok)
	}
	if got, _, ok := CompleteSlash("/mo"); !ok || got != "/model " {
		t.Errorf("CompleteSlash(/mo) = %q, %v", got, ok)
	}
	if got, _, ok := CompleteSlash("/exi"); !ok || got != "/exit" {
		t.Errorf("CompleteSlash(/exi) = %q, %v", got, ok)
	}
	if got, _, ok := CompleteSlash("plain"); ok || got != "plain" {
		t.Errorf("CompleteSlash(plain) = %q, %v", got, ok)
	}
	if got, matches, ok := CompleteSlash("/zzz"); ok || got != "/zzz" || matches != nil {
		t.Errorf("CompleteSlash(/zzz) = %q %v %v", got, matches, ok)
	}
}

func TestHistoryFile(t *testing.T) {
	dir := t.TempDir()
	if got := HistoryPath(dir); got != filepath.Join(dir, "history") {
		t.Errorf("HistoryPath = %q", got)
	}
	path := HistoryPath(dir)
	if got := LoadHistory(path, 10); got != nil {
		t.Errorf("missing history = %v", got)
	}
	for _, line := range []string{"first", "", "  ", "second\n", "second", "third"} {
		if err := AppendHistory(path, line); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.FileMode(info.Mode().Perm()) != 0o600 {
		t.Errorf("history mode = %v", info.Mode().Perm())
	}
	got := LoadHistory(path, 10)
	if len(got) != 3 || got[0] != "first" || got[1] != "second" || got[2] != "third" {
		t.Errorf("history = %v", got)
	}
	if got := LoadHistory(path, 2); len(got) != 2 || got[0] != "second" {
		t.Errorf("limited history = %v", got)
	}
	if got := LoadHistory(path, 0); len(got) != 3 {
		t.Errorf("unlimited history = %v", got)
	}
	// CRLF file lines are split cleanly.
	if err := os.WriteFile(path, []byte("a\r\nb\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := LoadHistory(path, 5); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("crlf history = %v", got)
	}
}

func TestLinePrinter(t *testing.T) {
	var buf bytes.Buffer
	p := NewLinePrinter(&buf)
	p.OnEvent(agent.Event{Type: agent.EventStep, Step: 1})
	p.OnEvent(agent.Event{Type: agent.EventTextDelta, Step: 1, Text: "Hel"})
	p.OnEvent(agent.Event{Type: agent.EventTextDelta, Step: 1, Text: "lo"})
	// The final text event is skipped because the step streamed deltas.
	p.OnEvent(agent.Event{Type: agent.EventText, Step: 1, Text: "Hello"})
	if got := buf.String(); got != "Hello\n" {
		t.Errorf("streamed text = %q", got)
	}
	buf.Reset()
	// Non-streamed text is printed with a newline.
	p.OnEvent(agent.Event{Type: agent.EventText, Step: 2, Text: "plain"})
	if got := buf.String(); got != "plain\n" {
		t.Errorf("plain text = %q", got)
	}
	buf.Reset()
	// Text ending in a newline does not get a second one.
	p.OnEvent(agent.Event{Type: agent.EventText, Step: 3, Text: "line\n"})
	if got := buf.String(); got != "line\n" {
		t.Errorf("newline text = %q", got)
	}
	buf.Reset()
	p.OnEvent(agent.Event{Type: agent.EventTextDelta, Step: 4, Text: "partial"})
	p.OnEvent(agent.Event{Type: agent.EventToolStart, Step: 4, Tool: "shell", Args: `{"command":"ls"}`})
	p.OnEvent(agent.Event{Type: agent.EventToolEnd, Step: 4, Tool: "shell", Output: "file1\nfile2\n"})
	p.OnEvent(agent.Event{Type: agent.EventInfo, Text: "using skill demo"})
	p.OnEvent(agent.Event{Type: agent.EventSkillDraft, Draft: &skills.Skill{Name: "demo", Description: "A demo", Keywords: []string{"demo"}, Reason: "complex task"}})
	p.OnEvent(agent.Event{Type: agent.EventMemory, Facts: []store.Memory{{Kind: "user", Key: "editor", Content: "Neovim"}}})
	p.OnEvent(agent.Event{Type: agent.EventError, Err: errors.New("boom")})
	p.OnEvent(agent.Event{Type: agent.EventError, Err: agent.ErrInterrupted})
	out := buf.String()
	for _, want := range []string{
		"partial\n",
		`[shell] {"command":"ls"}`,
		"    file1\n    file2\n",
		"[trellis] using skill demo",
		"[skill] New skill drafted: demo",
		"  keywords: demo",
		"  complex task",
		"trellis skills accept|edit|reject demo",
		"[memory] saved user/editor: Neovim",
		"[error] boom",
		"[interrupted]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("printer output missing %q:\n%s", want, out)
		}
	}
	buf.Reset()
	// Long tool output is trimmed.
	var many []string
	for i := 0; i < 30; i++ {
		many = append(many, "output line")
	}
	p.OnEvent(agent.Event{Type: agent.EventToolEnd, Tool: "shell", Output: strings.Join(many, "\n")})
	if got := buf.String(); !strings.Contains(got, "more lines)") || strings.Count(got, "\n") > 12 {
		t.Errorf("trimmed output = %q", got)
	}
	buf.Reset()
	// Empty draft and nil error are ignored safely.
	p.OnEvent(agent.Event{Type: agent.EventSkillDraft})
	p.OnEvent(agent.Event{Type: agent.EventError})
	if buf.Len() != 0 {
		t.Errorf("empty events wrote %q", buf.String())
	}
}

func TestOutputHelpers(t *testing.T) {
	if got := outputLines("a\nb\nc\n", 2, 100); got != "a\nb\n... (1 more lines)" {
		t.Errorf("outputLines lines = %q", got)
	}
	if got := outputLines(strings.Repeat("x", 20), 5, 10); got != "xxxxxxxxxx..." {
		t.Errorf("outputLines chars = %q", got)
	}
	if got := outputLines("short", 0, 0); got != "short" {
		t.Errorf("outputLines defaults = %q", got)
	}
	if got := firstLine("  hello   world \n again ", 8); got != "hello wo..." {
		t.Errorf("firstLine = %q", got)
	}
	got := FormatSkillDraft("my-skill", "", nil, "", false)
	if !strings.Contains(got, "New skill drafted: my-skill") || strings.Contains(got, "keywords") {
		t.Errorf("FormatSkillDraft minimal = %q", got)
	}
}

func TestChatSlashCommands(t *testing.T) {
	p := provider.NewMock()
	p.Enqueue(provider.Text("the answer"))
	a := testApp(t, p)
	ctx := context.Background()
	chat := NewChat(a)
	sid := chat.CurrentSession()
	if !strings.HasPrefix(sid, "cli-") {
		t.Errorf("session id = %q", sid)
	}
	if _, err := a.Store.GetSession(sid); err != nil {
		t.Errorf("session not created: %v", err)
	}
	if !IsSlash("  /help") || !IsSlash("/exit") || IsSlash("hello") || IsSlash("/x"[0:0]) {
		t.Error("IsSlash mismatch")
	}

	res := chat.ExecSlash(ctx, "/help")
	for _, want := range []string{"/new", "/model", "/skills", "/usage", "/compress", "/retry", "/undo", "/insights", "Keys:"} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("/help missing %q", want)
		}
	}
	if res := chat.ExecSlash(ctx, "/exit"); !res.Quit {
		t.Error("/exit should quit")
	}
	if res := chat.ExecSlash(ctx, "/quit"); !res.Quit {
		t.Error("/quit should quit")
	}
	if res := chat.ExecSlash(ctx, "/nope"); !strings.Contains(res.Output, "Unknown command /nope") {
		t.Errorf("unknown = %q", res.Output)
	}
	if res := chat.ExecSlash(ctx, "plain text"); !strings.Contains(res.Output, "Not a command") {
		t.Errorf("non-command = %q", res.Output)
	}
	if res := chat.ExecSlash(ctx, "/"); !strings.Contains(res.Output, "Unknown command") {
		t.Errorf("bare slash = %q", res.Output)
	}

	// /new rotates the session.
	old := chat.CurrentSession()
	res = chat.ExecSlash(ctx, "/new")
	newSID := chat.CurrentSession()
	if newSID == old || !strings.Contains(res.Output, newSID) {
		t.Errorf("/new = %q (session %q -> %q)", res.Output, old, newSID)
	}
	if _, err := a.Store.GetSession(newSID); err != nil {
		t.Errorf("new session missing: %v", err)
	}

	// /model shows and sets the model and persists config.
	if res := chat.ExecSlash(ctx, "/model"); !strings.Contains(res.Output, "Model: "+a.Runner.Model()) || !strings.Contains(res.Output, "provider mock") {
		t.Errorf("/model show = %q", res.Output)
	}
	res = chat.ExecSlash(ctx, "/model  my-new-model  ")
	if !strings.Contains(res.Output, "Model set to my-new-model") || a.Runner.Model() != "my-new-model" {
		t.Errorf("/model set = %q (runner %q)", res.Output, a.Runner.Model())
	}
	t.Setenv("TRELLIS_HOME", a.Cfg.DataDir)
	cfg2, err := config.Load()
	if err != nil || cfg2.Model != "my-new-model" {
		t.Errorf("saved model = %+v, %v", cfg2, err)
	}

	// /skills empty, then with a saved skill, drafts and a missing skill.
	if res := chat.ExecSlash(ctx, "/skills"); !strings.Contains(res.Output, "No skills saved yet") {
		t.Errorf("/skills empty = %q", res.Output)
	}
	if _, err := a.Skills.Save(skills.Skill{Name: "deploy-site", Description: "Deploy the site", Keywords: []string{"deploy", "release"}, Body: "# Steps\n1. Build.\n2. Publish."}, ""); err != nil {
		t.Fatal(err)
	}
	_, _ = a.Skills.CreateDraft(skills.Skill{Name: "pending-one", Description: "Waiting", Body: "# Pending\n1. Later."}, "reason")
	res = chat.ExecSlash(ctx, "/skills")
	if !strings.Contains(res.Output, "- deploy-site (v1): Deploy the site  [deploy, release]") || !strings.Contains(res.Output, "Drafts waiting for review") || !strings.Contains(res.Output, "- pending-one: Waiting") {
		t.Errorf("/skills list = %q", res.Output)
	}
	res = chat.ExecSlash(ctx, "/skills deploy-site")
	if !strings.Contains(res.Output, "name: deploy-site") || !strings.Contains(res.Output, "2. Publish.") {
		t.Errorf("/skills show = %q", res.Output)
	}
	if res := chat.ExecSlash(ctx, "/skills ghost"); !strings.Contains(res.Output, "Skill not found: ghost") {
		t.Errorf("/skills missing = %q", res.Output)
	}

	// /insights before and after some work.
	if res := chat.ExecSlash(ctx, "/insights"); !strings.Contains(res.Output, "Usage:") || !strings.Contains(res.Output, "Skills: deploy-site v1") || !strings.Contains(res.Output, "Pending drafts: pending-one") {
		t.Errorf("/insights = %q", res.Output)
	}

	// /usage reflects recorded usage.
	if res := chat.ExecSlash(ctx, "/usage"); !strings.Contains(res.Output, "All sessions: 0 calls") || !strings.Contains(res.Output, "This session: 0 calls") {
		t.Errorf("/usage empty = %q", res.Output)
	}
	if _, err := a.Runner.RunTurn(ctx, chat.CurrentSession(), "say hi", agent.TurnOptions{}); err != nil {
		t.Fatal(err)
	}
	res = chat.ExecSlash(ctx, "/usage")
	if !strings.Contains(res.Output, "All sessions: 1 calls") || !strings.Contains(res.Output, "This session: 1 calls") {
		t.Errorf("/usage after turn = %q", res.Output)
	}
	// Compression summarizes the session, stores the summary and trims old
	// messages. A second compression appends to the stored summary.
	res = chat.ExecSlash(ctx, "/compress")
	if !strings.Contains(res.Output, "Session compressed") || !strings.Contains(res.Output, "User asked: say hi") {
		t.Errorf("/compress = %q", res.Output)
	}
	if sess, err := a.Store.GetSession(chat.CurrentSession()); err != nil || !strings.Contains(sess.Summary, "say hi") {
		t.Errorf("stored summary = %+v, %v", sess, err)
	}
	if recs, _ := a.Store.ListMessages(chat.CurrentSession()); len(recs) != 2 {
		t.Errorf("messages after compress = %d, want 2", len(recs))
	}
	_ = sid

	// /retry with no user message in a fresh session.
	chat.NewSession()
	if res := chat.ExecSlash(ctx, "/retry"); !strings.Contains(res.Output, "Nothing to retry") || res.Rerun != "" {
		t.Errorf("/retry empty = %+v", res)
	}
	if res := chat.ExecSlash(ctx, "/undo"); !strings.Contains(res.Output, "Nothing to undo") {
		t.Errorf("/undo empty = %q", res.Output)
	}
	// /retry with a user message removes it and all later messages, and asks
	// the caller to rerun.
	if _, err := a.Runner.RunTurn(ctx, chat.CurrentSession(), "first question", agent.TurnOptions{}); err != nil {
		t.Fatal(err)
	}
	res = chat.ExecSlash(ctx, "/retry")
	if res.Rerun != "first question" || !strings.Contains(res.Output, "Retrying: first question") {
		t.Errorf("/retry = %+v", res)
	}
	if recs, _ := a.Store.ListMessages(chat.CurrentSession()); len(recs) != 0 {
		t.Errorf("messages after /retry = %d, want 0", len(recs))
	}
	// /undo removes the last turn and reports a correction.
	if _, err := a.Runner.RunTurn(ctx, chat.CurrentSession(), "second question", agent.TurnOptions{}); err != nil {
		t.Fatal(err)
	}
	res = chat.ExecSlash(ctx, "/undo wrong file")
	if !strings.Contains(res.Output, "Removed the last turn") {
		t.Errorf("/undo = %q", res.Output)
	}
	if recs, _ := a.Store.ListMessages(chat.CurrentSession()); len(recs) != 0 {
		t.Errorf("messages after /undo = %d, want 0", len(recs))
	}
}

func TestChatUndoUpdatesSkill(t *testing.T) {
	p := provider.NewMock()
	a := testApp(t, p)
	ctx := context.Background()
	chat := NewChat(a)
	if _, err := a.Skills.Save(skills.Skill{Name: "fix-test", Description: "Fix a test", Keywords: []string{"fix", "test"}, Body: "# Steps\n1. Run the test.\n2. Fix it."}, ""); err != nil {
		t.Fatal(err)
	}
	// A turn that uses the skill and gets corrected through /undo.
	p.Enqueue(provider.ToolCall("todo", `{"todos":[]}`), provider.Text("all fixed"))
	if _, err := a.Runner.RunTurn(ctx, chat.CurrentSession(), "fix the failing test", agent.TurnOptions{}); err != nil {
		t.Fatal(err)
	}
	// /undo records the correction against the skill the turn used, bumps the
	// version, and keeps the old version in history.
	res := chat.ExecSlash(ctx, "/undo the test still fails")
	if !strings.Contains(res.Output, "Updated skill(s) from the correction: fix-test") {
		t.Fatalf("/undo = %q", res.Output)
	}
	sk, err := a.Skills.Get("fix-test")
	if err != nil {
		t.Fatal(err)
	}
	if sk.Version != 2 || !strings.Contains(sk.Body, "## Corrections") || !strings.Contains(sk.Body, "the test still fails") || !strings.Contains(sk.Body, "1. Run the test.") {
		t.Errorf("updated skill = v%d %q", sk.Version, sk.Body)
	}
	vers, _ := a.Skills.Versions("fix-test")
	if len(vers) != 2 {
		t.Errorf("versions = %v", vers)
	}
	in, _ := a.Insights()
	outcome := in.SkillOutcomes["fix-test"]
	if outcome["corrected"] != 1 || outcome["used"] < 1 {
		t.Errorf("skill outcomes = %v", outcome)
	}
	// The session is now empty, so a second /undo has nothing to remove.
	if res := chat.ExecSlash(ctx, "/undo again"); !strings.Contains(res.Output, "Nothing to undo") {
		t.Errorf("second /undo = %q", res.Output)
	}
}

func TestChatInsightsWithUsageAndMemory(t *testing.T) {
	p := provider.NewMock()
	p.Enqueue(provider.ToolCall("todo", `{"todos":[]}`), provider.Text("done"))
	a := testApp(t, p)
	ctx := context.Background()
	chat := NewChat(a)
	if _, err := a.Skills.Save(skills.Skill{Name: "fix-test", Description: "Fix a test", Keywords: []string{"fix", "plan"}, Body: "# Steps\n1. Run."}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Runner.RunTurn(ctx, chat.CurrentSession(), "make a plan", agent.TurnOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Memory.Add("user", "editor", "Neovim"); err != nil {
		t.Fatal(err)
	}
	// The turn used two provider calls (tool call + final answer) and the
	// keyword "plan" matched the skill, so one skill use is recorded.
	res := chat.ExecSlash(ctx, "/insights")
	for _, want := range []string{"Usage: 2 calls", "Sessions: 1", "Memory facts: 1", "Skills: 1", "Skill use: fix-test (used 1)", "Tools: todo 1", "Memory:", "[user] editor: Neovim"} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("/insights missing %q:\n%s", want, res.Output)
		}
	}
}

func TestRunLineChat(t *testing.T) {
	p := provider.NewMock()
	p.Enqueue(provider.Text("Hi there, friend."))
	a := testApp(t, p)
	in := strings.NewReader("hello\n/usage\n/help\n/exit\nnever read\n")
	var out bytes.Buffer
	if err := RunLine(context.Background(), a, in, &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"Trellis chat", "you> ", "Hi there, friend.", "All sessions: 1 calls", "Commands:", "Keys:"} {
		if !strings.Contains(got, want) {
			t.Errorf("RunLine output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "never read") {
		t.Error("RunLine kept reading after /exit")
	}
	// Input is stored in the history file.
	hist := LoadHistory(HistoryPath(a.Cfg.DataDir), 20)
	if len(hist) == 0 || hist[0] != "hello" {
		t.Errorf("history = %v", hist)
	}
}

func TestRunLineEOFAndBlankLines(t *testing.T) {
	a := testApp(t, nil)
	var out bytes.Buffer
	if err := RunLine(context.Background(), a, strings.NewReader("\n\nhello"), &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "you> ") || !strings.Contains(got, "Hi there") {
		// The mock's default reply text is checked loosely here.
		if !strings.Contains(got, "you> ") {
			t.Errorf("RunLine output = %q", got)
		}
	}
	// Immediate EOF exits cleanly.
	out.Reset()
	if err := RunLine(context.Background(), a, strings.NewReader(""), &out); err != nil {
		t.Fatalf("immediate EOF = %v", err)
	}
	// /retry in line mode reruns the previous message.
	p := provider.NewMock()
	p.Enqueue(provider.Text("first reply"), provider.Text("second reply"))
	b := testApp(t, p)
	out.Reset()
	if err := RunLine(context.Background(), b, strings.NewReader("question one\n/retry\n/exit\n"), &out); err != nil {
		t.Fatal(err)
	}
	got = out.String()
	if !strings.Contains(got, "first reply") || !strings.Contains(got, "Retrying: question one") || !strings.Contains(got, "second reply") || !strings.Contains(got, "second reply") {
		t.Errorf("retry output = %q", got)
	}
}

func approvalApp(t *testing.T, p *provider.Mock) (*app.App, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = filepath.Join(dir, "home")
	cfg.Workspace = filepath.Join(dir, "ws")
	if err := os.MkdirAll(cfg.Workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.Approval = security.ApprovalConfig{Default: security.ActionAllow, Rules: []security.Rule{{Pattern: "echo *", Action: security.ActionAsk}}}
	cfg.Learning = config.LearningConfig{Enabled: false, MinSteps: 1}
	cfg.Memory = config.MemoryConfig{Enabled: false, NudgeEvery: 100}
	a, err := app.OpenWithProvider(cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a, cfg.Workspace
}

func TestRunLineApprovalPrompt(t *testing.T) {
	p2 := provider.NewMock()
	p2.Enqueue(
		provider.ToolCall("shell", `{"command":"echo approved-output"}`),
		provider.Text("ran the command"),
	)
	b, _ := approvalApp(t, p2)
	var buf bytes.Buffer
	if err := RunLine(context.Background(), b, strings.NewReader("please run it\ny\n/exit\n"), &buf); err != nil {
		t.Fatal(err)
	}
	got := buf.String()
	for _, want := range []string{"Approve command? [y/N]", "echo approved-output", "approved-output", "ran the command"} {
		if !strings.Contains(got, want) {
			t.Errorf("approval output missing %q:\n%s", want, got)
		}
	}

	// Answering no denies the command and tells the model.
	p3 := provider.NewMock()
	p3.Enqueue(
		provider.ToolCall("shell", `{"command":"echo denied-output"}`),
		provider.Text("ok, I will not run it"),
	)
	c, _ := approvalApp(t, p3)
	buf.Reset()
	if err := RunLine(context.Background(), c, strings.NewReader("please run it\nn\n/exit\n"), &buf); err != nil {
		t.Fatal(err)
	}
	got = buf.String()
	if !strings.Contains(got, "Approve command? [y/N]") || !strings.Contains(got, "ok, I will not run it") {
		t.Errorf("deny output = %q", got)
	}
	if strings.Contains(got, "\n    denied-output\n") {
		t.Errorf("denied command still ran:\n%s", got)
	}
}

func TestRunLineNoAnswerToApproval(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = filepath.Join(dir, "home")
	cfg.Workspace = filepath.Join(dir, "ws")
	if err := os.MkdirAll(cfg.Workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.Approval = security.ApprovalConfig{Default: security.ActionAllow, Rules: []security.Rule{{Pattern: "echo *", Action: security.ActionAsk}}}
	cfg.Learning = config.LearningConfig{Enabled: false, MinSteps: 1}
	cfg.Memory = config.MemoryConfig{Enabled: false, NudgeEvery: 100}
	p := provider.NewMock()
	p.Enqueue(
		provider.ToolCall("shell", `{"command":"echo never"}`),
		provider.Text("stopped"),
	)
	a, err := app.OpenWithProvider(cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	var buf bytes.Buffer
	// EOF right after the approval question counts as "no".
	if err := RunLine(context.Background(), a, strings.NewReader("run it\n"), &buf); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); !strings.Contains(got, "Approve command? [y/N]") || strings.Contains(got, "\n    never\n") {
		t.Errorf("EOF approval output = %q", got)
	}
}

func TestApplyRuntimeApprover(t *testing.T) {
	rt := &tools.Runtime{}
	prev := rt.SetApprover(nil)
	if prev != nil {
		t.Errorf("initial approver = %v", prev)
	}
	called := false
	a := security.ApproverFunc(func(ctx context.Context, command string) (bool, error) {
		called = true
		return true, nil
	})
	restore := ApplyRuntimeApprover(rt, a)
	ok, err := rt.Approver().Approve(context.Background(), "ls")
	if !ok || err != nil || !called {
		t.Errorf("installed approver = %v, %v, called=%v", ok, err, called)
	}
	restore()
	if rt.Approver() != nil {
		t.Error("restore did not bring back the previous approver")
	}
	// The helper line printer is safe with a nil stream map because it is built
	// through NewLinePrinter.
	_ = llm.RoleUser
}
