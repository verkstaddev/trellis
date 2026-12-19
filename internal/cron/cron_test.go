package cron

import (
	"testing"
	"time"
)

func at(s string) time.Time {
	layout := "2006-01-02 15:04"
	if len(s) > 16 {
		layout = "2006-01-02 15:04:05"
	}
	t, err := time.ParseInLocation(layout, s, time.UTC)
	if err != nil {
		panic(err)
	}
	return t
}

func TestParseValid(t *testing.T) {
	cases := []struct {
		expr string
		want string // canonical: expr parsed and String returns input
	}{
		{"* * * * *", "* * * * *"},
		{"0 9 * * 1-5", "0 9 * * 1-5"},
		{"*/15 * * * *", "*/15 * * * *"},
		{"0 0 1 JAN *", "0 0 1 JAN *"},
		{"0 0 * * SUN", "0 0 * * SUN"},
		{"5,10,15 * * * *", "5,10,15 * * * *"},
		{"0 12 1-15/2 * *", "0 12 1-15/2 * *"},
		{"0 0 1 * 7", "0 0 1 * 7"},
		{"30 4 * * sat", "30 4 * * sat"},
		{"0-59/20 0 1 1 0", "0-59/20 0 1 1 0"},
		{"1/10 * * * *", "1/10 * * * *"},
		{"0 9 * * ?", "0 9 * * ?"},
		{"@daily", "@daily"},
		{"@hourly", "@hourly"},
		{"@weekly", "@weekly"},
		{"@monthly", "@monthly"},
		{"@yearly", "@yearly"},
		{"@annually", "@annually"},
		{"@midnight", "@midnight"},
		{"  *  *  *  *  *  ", "*  *  *  *  *"},
		{"0 0 * * MON-FRI", "0 0 * * MON-FRI"},
		{"0 0 * DEC-FEB *", ""}, // invalid range ordering, checked below
	}
	for _, tc := range cases {
		s, err := Parse(tc.expr)
		if tc.want == "" {
			if err == nil {
				t.Errorf("Parse(%q) should fail", tc.expr)
			}
			continue
		}
		if err != nil {
			t.Errorf("Parse(%q) error: %v", tc.expr, err)
			continue
		}
		if s.String() != tc.want {
			t.Errorf("String() = %q, want %q", s.String(), tc.want)
		}
	}
}

func TestParseInvalid(t *testing.T) {
	bad := []string{
		"", "   ", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *",
		"* * 0 * *", "* * 32 * *", "* * * 13 *", "* * * 0 *", "* * * * 8",
		"*/0 * * * *", "1-5/0 * * * *", "5-1 * * * *", "abc * * * *",
		"@sometimes", "1,,2 * * * *", "*/x * * * *", "-1 * * * *", "1- * * * *",
		"*/-2 * * * *", "*/ * * * *", "1/ * * * *", "* * * * MONDAY", "0 0 31 FEB *x",
		"0 0 * * 1-8", "1-5-7 * * * *",
	}
	for _, expr := range bad {
		if s, err := Parse(expr); err == nil {
			t.Errorf("Parse(%q) should fail, got %v", expr, s)
		}
	}
}

func TestMatches(t *testing.T) {
	type check struct {
		expr string
		when string
		want bool
	}
	cases := []check{
		{"* * * * *", "2026-03-04 12:34", true},
		{"0 9 * * *", "2026-03-04 09:00", true},
		{"0 9 * * *", "2026-03-04 09:01", false},
		{"0 9 * * *", "2026-03-04 10:00", false},
		{"*/15 * * * *", "2026-03-04 10:45", true},
		{"*/15 * * * *", "2026-03-04 10:46", false},
		{"0 9 * * 1-5", "2026-03-04 09:00", true},  // Wednesday
		{"0 9 * * 1-5", "2026-03-07 09:00", false}, // Saturday
		{"0 9 * * 0", "2026-03-08 09:00", true},    // Sunday
		{"0 9 * * 7", "2026-03-08 09:00", true},    // Sunday as 7
		{"0 9 * * 7", "2026-03-09 09:00", false},   // Monday
		{"0 0 1 JAN *", "2026-01-01 00:00", true},
		{"0 0 1 JAN *", "2026-02-01 00:00", false},
		{"0 0 1 * *", "2026-02-01 00:00", true},
		{"0 0 * * 0", "2026-03-08 00:00", true},
		{"0 0 13 * FRI", "2026-03-13 00:00", true}, // both dom and dow match
		{"0 0 13 * FRI", "2026-03-14 00:00", false},
		// OR rule: either the 13th or any Friday.
		{"0 0 13 * FRI", "2026-03-06 00:00", true}, // Friday, not the 13th
		{"0 0 13 * FRI", "2026-04-13 00:00", true}, // Monday the 13th
		{"0 0 13 * FRI", "2026-04-14 00:00", false},
		// dom wildcard: dow only.
		{"0 0 * * FRI", "2026-04-13 00:00", false},
		// dow wildcard: dom only.
		{"0 0 13 * *", "2026-03-06 00:00", false},
		// Step range and lists.
		{"0-30/10 8 * * *", "2026-03-04 08:20", true},
		{"0-30/10 8 * * *", "2026-03-04 08:25", false},
		{"5,35 14 * * *", "2026-03-04 14:35", true},
		{"5,35 14 * * *", "2026-03-04 14:36", false},
		{"0 0 1,15 * *", "2026-03-15 00:00", true},
		{"0 0 1,15 * *", "2026-03-16 00:00", false},
		{"0 0 * * SAT,SUN", "2026-03-08 00:00", true},
		{"0 0 * * SAT,SUN", "2026-03-06 00:00", false},
		{"0 0 * JAN-MAR *", "2026-02-10 00:00", true},
		{"0 0 * JAN-MAR *", "2026-04-10 00:00", false},
	}
	for _, tc := range cases {
		s, err := Parse(tc.expr)
		if err != nil {
			t.Errorf("Parse(%q): %v", tc.expr, err)
			continue
		}
		if got := s.Matches(at(tc.when)); got != tc.want {
			t.Errorf("Matches(%q, %s) = %v, want %v", tc.expr, tc.when, got, tc.want)
		}
	}
}

func TestCronNext(t *testing.T) {
	cases := []struct {
		expr string
		from string
		want string
	}{
		{"* * * * *", "2026-03-04 12:34", "2026-03-04 12:35"},
		{"* * * * *", "2026-03-04 12:34:59", "2026-03-04 12:35"},
		{"*/15 * * * *", "2026-03-04 12:34", "2026-03-04 12:45"},
		{"*/15 * * * *", "2026-03-04 12:45", "2026-03-04 13:00"},
		{"0 9 * * *", "2026-03-04 08:59", "2026-03-04 09:00"},
		{"0 9 * * *", "2026-03-04 09:00", "2026-03-05 09:00"},
		{"0 9 * * 1-5", "2026-03-06 09:00", "2026-03-09 09:00"}, // Friday to Monday
		{"0 9 * * 1-5", "2026-03-07 10:00", "2026-03-09 09:00"}, // Saturday
		{"30 4 * * sat", "2026-03-04 00:00", "2026-03-07 04:30"},
		{"0 0 1 * *", "2026-01-15 00:00", "2026-02-01 00:00"},
		{"0 0 1 JAN *", "2026-01-01 00:00", "2027-01-01 00:00"},
		{"0 0 31 * *", "2026-01-31 00:00", "2026-03-31 00:00"}, // no Feb 31
		{"0 0 31 * *", "2026-03-31 00:00", "2026-05-31 00:00"},
		{"0 0 29 2 *", "2026-03-01 00:00", "2028-02-29 00:00"},
		{"59 23 31 12 *", "2026-12-31 23:59", "2027-12-31 23:59"},
		{"@daily", "2026-03-04 10:00", "2026-03-05 00:00"},
		{"@hourly", "2026-03-04 10:59", "2026-03-04 11:00"},
		{"@weekly", "2026-03-04 10:00", "2026-03-08 00:00"}, // next Sunday
		{"@monthly", "2026-03-04 10:00", "2026-04-01 00:00"},
		{"@yearly", "2026-03-04 10:00", "2027-01-01 00:00"},
		{"1/10 * * * *", "2026-03-04 12:01", "2026-03-04 12:11"},
		{"1/10 * * * *", "2026-03-04 12:51", "2026-03-04 13:01"},
		{"0 0 13 * FRI", "2026-03-07 00:00", "2026-03-13 00:00"},
		{"0 0 13 * FRI", "2026-03-13 00:00", "2026-03-20 00:00"}, // next Friday
	}
	for _, tc := range cases {
		s, err := Parse(tc.expr)
		if err != nil {
			t.Errorf("Parse(%q): %v", tc.expr, err)
			continue
		}
		got := s.Next(at(tc.from))
		if got.IsZero() || !got.Equal(at(tc.want)) {
			t.Errorf("Next(%q, %s) = %v, want %s", tc.expr, tc.from, got, tc.want)
		}
	}
}

func TestNextImpossibleAndLocation(t *testing.T) {
	s, err := Parse("0 0 31 2 *")
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Next(at("2026-01-01 00:00")); !got.IsZero() {
		t.Errorf("Feb 31 should never match, got %v", got)
	}
	// The result keeps the input location.
	loc := time.FixedZone("UTC+10", 10*3600)
	from := time.Date(2026, 3, 4, 8, 59, 0, 0, loc)
	daily, _ := Parse("0 9 * * *")
	next := daily.Next(from)
	if next.Location() != loc {
		t.Errorf("location = %v, want %v", next.Location(), loc)
	}
	if next.Hour() != 9 || next.Minute() != 0 || next.Day() != 4 {
		t.Errorf("next = %v", next)
	}
	// Input with seconds/nanoseconds is truncated to the minute.
	from2 := time.Date(2026, 3, 4, 8, 59, 30, 500, loc)
	if n := daily.Next(from2); !n.Equal(time.Date(2026, 3, 4, 9, 0, 0, 0, loc)) {
		t.Errorf("next from %v = %v", from2, n)
	}
}
