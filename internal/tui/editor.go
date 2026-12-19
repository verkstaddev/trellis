// Package tui is the terminal interface: a raw-mode chat screen with a
// multiline editor, slash-command autocomplete, history, streaming tool
// output, interrupt and redirect, plus a line-mode fallback for pipes and
// tests. Slash commands are shared by both modes.
package tui

import (
	"strings"
	"unicode/utf8"
)

// KeyType identifies a decoded key press.
type KeyType int

const (
	KeyRune KeyType = iota
	KeyEnter
	KeyNewline // Ctrl+J or Alt+Enter
	KeyBackspace
	KeyDelete
	KeyLeft
	KeyRight
	KeyUp
	KeyDown
	KeyHome
	KeyEnd
	KeyCtrlC
	KeyCtrlD
	KeyCtrlL
	KeyCtrlU
	KeyCtrlK
	KeyCtrlW
	KeyCtrlA
	KeyCtrlE
	KeyTab
	KeyEsc
	KeyUnknown
)

// Key is one decoded key press.
type Key struct {
	Type KeyType
	Rune rune
}

// ParseKeys decodes raw terminal bytes into key presses. It understands
// common ANSI escape sequences (arrows, Home/End, Delete), Alt+Enter, the
// control keys used by the editor, and bracketed paste.
func ParseKeys(data []byte) []Key {
	var keys []Key
	for i := 0; i < len(data); {
		b := data[i]
		if b == 0x1b {
			// Bracketed paste: ESC [ 200 ~ ... ESC [ 201 ~
			if hasPrefix(data[i:], "\x1b[200~") {
				rest := data[i+6:]
				end := indexOf(rest, "\x1b[201~")
				var content []byte
				if end < 0 {
					content = rest
					i = len(data)
				} else {
					content = rest[:end]
					i += 6 + end + 6
				}
				for len(content) > 0 {
					r, size := utf8.DecodeRune(content)
					if r == utf8.RuneError && size <= 1 {
						break
					}
					if r != '\r' {
						keys = append(keys, Key{Type: KeyRune, Rune: r})
					}
					content = content[size:]
				}
				continue
			}
			if i+1 < len(data) {
				next := data[i+1]
				if next == '\r' || next == '\n' {
					keys = append(keys, Key{Type: KeyNewline})
					i += 2
					continue
				}
				if next == '[' || next == 'O' {
					// CSI / SS3 sequence: find the final byte 0x40-0x7E.
					j := i + 2
					for j < len(data) && !(data[j] >= 0x40 && data[j] <= 0x7E) {
						j++
					}
					if j < len(data) {
						seq := string(data[i+2 : j+1])
						keys = append(keys, csiKey(seq))
						i = j + 1
						continue
					}
					// Incomplete sequence: treat as unknown and stop.
					keys = append(keys, Key{Type: KeyEsc})
					i = len(data)
					continue
				}
			}
			keys = append(keys, Key{Type: KeyEsc})
			i++
			continue
		}
		switch b {
		case '\r':
			keys = append(keys, Key{Type: KeyEnter})
			i++
		case '\n':
			// Terminals send \r for Enter and \n for Ctrl+J.
			keys = append(keys, Key{Type: KeyNewline})
			i++
		case 0x03:
			keys = append(keys, Key{Type: KeyCtrlC})
			i++
		case 0x04:
			keys = append(keys, Key{Type: KeyCtrlD})
			i++
		case 0x7f, 0x08:
			keys = append(keys, Key{Type: KeyBackspace})
			i++
		case '\t':
			keys = append(keys, Key{Type: KeyTab})
			i++
		case 0x0c:
			keys = append(keys, Key{Type: KeyCtrlL})
			i++
		case 0x15:
			keys = append(keys, Key{Type: KeyCtrlU})
			i++
		case 0x0b:
			keys = append(keys, Key{Type: KeyCtrlK})
			i++
		case 0x17:
			keys = append(keys, Key{Type: KeyCtrlW})
			i++
		case 0x01:
			keys = append(keys, Key{Type: KeyCtrlA})
			i++
		case 0x05:
			keys = append(keys, Key{Type: KeyCtrlE})
			i++
		default:
			if b < 0x20 {
				keys = append(keys, Key{Type: KeyUnknown})
				i++
				continue
			}
			r, size := utf8.DecodeRune(data[i:])
			if r == utf8.RuneError && size <= 1 {
				i++
				continue
			}
			keys = append(keys, Key{Type: KeyRune, Rune: r})
			i += size
		}
	}
	return keys
}

func hasPrefix(b []byte, s string) bool {
	return len(b) >= len(s) && string(b[:len(s)]) == s
}

func indexOf(b []byte, s string) int {
	for i := 0; i+len(s) <= len(b); i++ {
		if string(b[i:i+len(s)]) == s {
			return i
		}
	}
	return -1
}

func csiKey(seq string) Key {
	// seq is the part between ESC [ (or ESC O) and the final byte, e.g. "A", "1;5C", "3~".
	if len(seq) == 0 {
		return Key{Type: KeyUnknown}
	}
	final := seq[len(seq)-1]
	params := seq[:len(seq)-1]
	// Modifier 3 (Alt) + arrow is not used; modifier 5 (Ctrl) maps to plain
	// movement so Ctrl+arrows work like arrows.
	if idx := strings.Index(params, ";"); idx >= 0 {
		mod := params[idx+1:]
		if mod == "3" || strings.HasPrefix(mod, "3") {
			return Key{Type: KeyUnknown}
		}
	}
	switch final {
	case 'A':
		return Key{Type: KeyUp}
	case 'B':
		return Key{Type: KeyDown}
	case 'C':
		return Key{Type: KeyRight}
	case 'D':
		return Key{Type: KeyLeft}
	case 'H':
		return Key{Type: KeyHome}
	case 'F':
		return Key{Type: KeyEnd}
	case '~':
		switch params {
		case "1", "7":
			return Key{Type: KeyHome}
		case "4", "8":
			return Key{Type: KeyEnd}
		case "3":
			return Key{Type: KeyDelete}
		}
	}
	return Key{Type: KeyUnknown}
}

// Editor is a multiline text editor with cursor movement and input history.
// It is pure state: feed keys with Handle and read the value.
type Editor struct {
	runes    []rune
	cursor   int
	history  []string
	histIdx  int
	stash    string
	maxBytes int
}

// NewEditor returns an empty editor with history attached.
func NewEditor(history []string) *Editor {
	e := &Editor{history: append([]string(nil), history...), maxBytes: 64 << 10}
	e.histIdx = len(e.history)
	return e
}

// Value returns the current text.
func (e *Editor) Value() string { return string(e.runes) }

// SetValue replaces the text and moves the cursor to the end. History
// browsing is reset.
func (e *Editor) SetValue(s string) {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	e.runes = []rune(s)
	e.cursor = len(e.runes)
	e.histIdx = len(e.history)
	e.stash = ""
}

// SetHistory replaces the history list.
func (e *Editor) SetHistory(h []string) {
	e.history = append([]string(nil), h...)
	e.histIdx = len(e.history)
}

// Cursor returns the cursor position in runes.
func (e *Editor) Cursor() int { return e.cursor }

// Len returns the number of runes.
func (e *Editor) Len() int { return len(e.runes) }

// Clear empties the editor and resets history browsing.
func (e *Editor) Clear() {
	e.runes = nil
	e.cursor = 0
	e.histIdx = len(e.history)
	e.stash = ""
}

// Insert inserts text at the cursor.
func (e *Editor) Insert(s string) {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	if len(s) == 0 {
		return
	}
	in := []rune(s)
	if len(e.runes)+len(in) > e.maxBytes {
		return
	}
	out := make([]rune, 0, len(e.runes)+len(in))
	out = append(out, e.runes[:e.cursor]...)
	out = append(out, in...)
	out = append(out, e.runes[e.cursor:]...)
	e.runes = out
	e.cursor += len(in)
}

// Handle applies one key to the editor. Command keys (Enter, Ctrl+C, Tab, Esc
// and so on) are left to the caller.
func (e *Editor) Handle(k Key) {
	switch k.Type {
	case KeyRune:
		if k.Rune == '\n' || k.Rune == '\r' {
			e.Insert("\n")
			return
		}
		if k.Rune < 0x20 && k.Rune != '\t' {
			return
		}
		if len(e.runes) >= e.maxBytes {
			return
		}
		e.runes = append(e.runes, 0)
		copy(e.runes[e.cursor+1:], e.runes[e.cursor:])
		e.runes[e.cursor] = k.Rune
		e.cursor++
	case KeyNewline:
		e.Insert("\n")
	case KeyBackspace:
		if e.cursor > 0 {
			e.runes = append(e.runes[:e.cursor-1], e.runes[e.cursor:]...)
			e.cursor--
		}
	case KeyDelete:
		if e.cursor < len(e.runes) {
			e.runes = append(e.runes[:e.cursor], e.runes[e.cursor+1:]...)
		}
	case KeyLeft:
		if e.cursor > 0 {
			e.cursor--
		}
	case KeyRight:
		if e.cursor < len(e.runes) {
			e.cursor++
		}
	case KeyHome, KeyCtrlA:
		// Beginning of the current line.
		for e.cursor > 0 && e.runes[e.cursor-1] != '\n' {
			e.cursor--
		}
	case KeyEnd, KeyCtrlE:
		for e.cursor < len(e.runes) && e.runes[e.cursor] != '\n' {
			e.cursor++
		}
	case KeyCtrlU:
		// Delete from start of line to cursor.
		start := e.cursor
		for start > 0 && e.runes[start-1] != '\n' {
			start--
		}
		e.runes = append(e.runes[:start], e.runes[e.cursor:]...)
		e.cursor = start
	case KeyCtrlK:
		// Delete from cursor to end of line.
		end := e.cursor
		for end < len(e.runes) && e.runes[end] != '\n' {
			end++
		}
		e.runes = append(e.runes[:e.cursor], e.runes[end:]...)
	case KeyCtrlW:
		// Delete the word before the cursor.
		i := e.cursor
		for i > 0 && (e.runes[i-1] == ' ' || e.runes[i-1] == '\t' || e.runes[i-1] == '\n') {
			i--
		}
		for i > 0 && e.runes[i-1] != ' ' && e.runes[i-1] != '\t' && e.runes[i-1] != '\n' {
			i--
		}
		e.runes = append(e.runes[:i], e.runes[e.cursor:]...)
		e.cursor = i
	case KeyUp:
		// In a multi-line prompt, move between lines first; history only
		// takes over at the first line.
		if !e.moveLine(-1) {
			e.historyMove(-1)
		}
	case KeyDown:
		if !e.moveLine(1) {
			e.historyMove(1)
		}
	}
}

// moveLine moves the cursor one line up or down while keeping the column
// where possible. It returns false when there is no line in that direction.
func (e *Editor) moveLine(dir int) bool {
	line, col := e.CursorLineCol()
	start := e.cursor - col
	if dir < 0 {
		if line == 0 {
			return false
		}
		prevEnd := start - 1
		prevStart := prevEnd
		for prevStart > 0 && e.runes[prevStart-1] != '\n' {
			prevStart--
		}
		e.cursor = prevStart + min(col, prevEnd-prevStart)
		return true
	}
	end := start + col
	for end < len(e.runes) && e.runes[end] != '\n' {
		end++
	}
	if end >= len(e.runes) {
		return false
	}
	nextStart := end + 1
	nextEnd := nextStart
	for nextEnd < len(e.runes) && e.runes[nextEnd] != '\n' {
		nextEnd++
	}
	e.cursor = nextStart + min(col, nextEnd-nextStart)
	return true
}

func (e *Editor) historyMove(dir int) {
	if len(e.history) == 0 {
		return
	}
	next := e.histIdx + dir
	if next < 0 || next > len(e.history) {
		return
	}
	if e.histIdx == len(e.history) {
		e.stash = string(e.runes)
	}
	e.histIdx = next
	if e.histIdx == len(e.history) {
		e.runes = []rune(e.stash)
	} else {
		e.runes = []rune(e.history[e.histIdx])
	}
	e.cursor = len(e.runes)
}

// BracketRunes returns start and end offsets of the current line around the
// cursor. It is used by the renderer to show the right window of multiline
// input.
func (e *Editor) CursorLineCol() (line, col int) {
	for i := 0; i < e.cursor && i < len(e.runes); i++ {
		if e.runes[i] == '\n' {
			line++
			col = 0
		} else {
			col++
		}
	}
	return line, col
}

// SlashCommand describes one slash command.
type SlashCommand struct {
	Name      string
	Args      string
	Summary   string
	TakesArgs bool
}

// SlashCommands is the list shown in help and autocomplete.
var SlashCommands = []SlashCommand{
	{Name: "/new", Summary: "Start a new session"},
	{Name: "/model", Args: "[name]", Summary: "Show or change the model", TakesArgs: true},
	{Name: "/skills", Args: "[name]", Summary: "List skills or show one in full", TakesArgs: true},
	{Name: "/usage", Summary: "Show token usage"},
	{Name: "/compress", Summary: "Summarize and trim this session"},
	{Name: "/retry", Summary: "Run the last user message again"},
	{Name: "/undo", Args: "[note]", Summary: "Remove the last turn and teach the skill", TakesArgs: true},
	{Name: "/insights", Summary: "Show usage and what Trellis learned"},
	{Name: "/help", Summary: "List commands"},
	{Name: "/exit", Summary: "Quit"},
	{Name: "/quit", Summary: "Quit"},
}

// SlashPrefix returns the slash word being typed, or "" when autocomplete is
// not active. Autocomplete is active only while the text is one slash word on
// the first line.
func SlashPrefix(value string) string {
	if !strings.HasPrefix(value, "/") {
		return ""
	}
	if strings.ContainsAny(value, " \t\n") {
		return ""
	}
	return value
}

// MatchCommands returns the commands matching a slash prefix.
func MatchCommands(prefix string) []SlashCommand {
	prefix = strings.ToLower(strings.TrimSpace(prefix))
	var out []SlashCommand
	for _, c := range SlashCommands {
		if strings.HasPrefix(c.Name, prefix) {
			out = append(out, c)
		}
	}
	// Exact matches sort first.
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j].Name == prefix && out[i].Name != prefix {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// CompleteSlash completes the current slash word to the first match. It
// returns the completed value, the matches and whether completion happened.
func CompleteSlash(value string) (string, []SlashCommand, bool) {
	prefix := SlashPrefix(value)
	if prefix == "" {
		return value, nil, false
	}
	matches := MatchCommands(prefix)
	if len(matches) == 0 {
		return value, nil, false
	}
	chosen := matches[0]
	// If the prefix is already an exact command name, cycle to the next one.
	if prefix == chosen.Name && len(matches) > 1 {
		chosen = matches[1]
	}
	completed := chosen.Name
	if chosen.TakesArgs {
		completed += " "
	}
	return completed, matches, true
}
