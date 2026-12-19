package tui

import (
	"strings"
	"testing"
)

// TestComposeScreenSmallTerminalsNeverPanics exercises tiny heights and widths
// with a long multi-line input, an open autocomplete popup and an approval bar.
func TestComposeScreenSmallTerminalsNeverPanics(t *testing.T) {
	long := strings.Repeat("line of input\n", 8) + "last"
	cursor := len([]rune(long))
	popup := []SlashCommand{
		{Name: "/new", Summary: "Start a new session"},
		{Name: "/model", Args: "[name]", Summary: "Show or change the model"},
		{Name: "/skills", Args: "[name]", Summary: "List skills"},
		{Name: "/usage", Summary: "Show token usage"},
	}
	for _, h := range []int{8, 9, 10, 12, 24} {
		for _, w := range []int{20, 30, 80} {
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("composeScreen(width=%d, height=%d) panicked: %v", w, h, r)
					}
				}()
				rows, curRow, curCol := composeScreen(screenInput{
					width: w, height: h, header: "header",
					entries: []entry{{kind: entSystem, text: "welcome"}},
					input:   long, cursor: cursor, popup: popup,
					approval: "approve: rm -rf build", status: "status",
				})
				if len(rows) != h {
					t.Errorf("width=%d height=%d: rows=%d, want %d", w, h, len(rows), h)
				}
				if curRow < 0 || curRow >= h || curCol < 0 {
					t.Errorf("width=%d height=%d: cursor=(%d,%d) out of range", w, h, curRow, curCol)
				}
				for i, r := range rows {
					if strings.Contains(r.text, "\x1b") {
						t.Errorf("row %d has ANSI in debug/plain mode: %q", i, r.text)
					}
				}
			}()
		}
	}
	// The approval bar and status line must remain visible on the smallest
	// supported screen.
	rows, _, _ := composeScreen(screenInput{
		width: 40, height: 8, header: "h", input: long, cursor: cursor,
		popup: popup, approval: "approve me", status: "stat",
	})
	joined := ""
	for _, r := range rows {
		joined += r.text + "\n"
	}
	if !strings.Contains(joined, "approve me") || !strings.Contains(joined, "stat") {
		t.Errorf("approval or status missing on 40x8 screen:\n%s", joined)
	}
	// And no row is ever wider than the terminal after padding.
	for i, r := range rows {
		if n := len([]rune(r.text)); n > 40 {
			t.Errorf("row %d width %d > 40: %q", i, n, r.text)
		}
	}
}
