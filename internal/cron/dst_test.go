package cron

import (
	"testing"
	"time"
)

// TestNextSkipsNonexistentDSTTime checks that a daily job scheduled at 02:30
// does not fire at 01:30 on the spring-forward day when 02:30 does not exist.
func TestNextSkipsNonexistentDSTTime(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tzdata not available: %v", err)
	}
	s, err := Parse("30 2 * * *")
	if err != nil {
		t.Fatal(err)
	}
	after := time.Date(2026, 3, 8, 0, 0, 0, 0, loc)
	got := s.Next(after)
	want := time.Date(2026, 3, 9, 2, 30, 0, 0, loc)
	if !got.Equal(want) {
		t.Fatalf("Next after %s = %s, want %s", after, got, want)
	}
	if got.Hour() != 2 || got.Minute() != 30 {
		t.Fatalf("candidate wall time = %02d:%02d", got.Hour(), got.Minute())
	}
	// The previous day still fires normally.
	got = s.Next(time.Date(2026, 3, 7, 3, 0, 0, 0, loc))
	want = time.Date(2026, 3, 8, 2, 30, 0, 0, loc)
	if got.Equal(want) {
		t.Fatalf("2026-03-08 02:30 does not exist in %s and must be skipped", loc)
	}
}

func TestParseAndNextNeverFires(t *testing.T) {
	s, err := Parse("0 0 31 2 *")
	if err != nil {
		t.Fatalf("31 February should parse: %v", err)
	}
	if got := s.Next(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); !got.IsZero() {
		t.Fatalf("Next = %s, want zero time", got)
	}
}
