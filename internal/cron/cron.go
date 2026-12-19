// Package cron implements a five-field cron parser and a persistent
// scheduler. Expressions use the classic layout:
//
//	minute hour day-of-month month day-of-week
//
// Each field accepts *, lists (a,b), ranges (a-b), steps (*/n, a-b/n, a/n) and
// month/day names (JAN-DEC, SUN-SAT). Day-of-week 0 and 7 both mean Sunday.
// When both day-of-month and day-of-week are restricted, a day matches if
// either one matches (the usual Vixie cron rule).
package cron

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Schedule is a parsed cron expression.
type Schedule struct {
	expr    string
	minute  uint64
	hour    uint64
	dom     uint64
	month   uint64
	dow     uint64
	domStar bool
	dowStar bool
}

var monthNames = map[string]int{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
	"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
}

var dowNames = map[string]int{
	"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
}

var aliases = map[string]string{
	"@yearly":   "0 0 1 1 *",
	"@annually": "0 0 1 1 *",
	"@monthly":  "0 0 1 * *",
	"@weekly":   "0 0 * * 0",
	"@daily":    "0 0 * * *",
	"@midnight": "0 0 * * *",
	"@hourly":   "0 * * * *",
}

// Parse parses a five-field cron expression or one of the @ aliases.
func Parse(expr string) (*Schedule, error) {
	orig := strings.TrimSpace(expr)
	if orig == "" {
		return nil, errors.New("cron: empty expression")
	}
	text := orig
	if strings.HasPrefix(orig, "@") {
		expanded, ok := aliases[strings.ToLower(orig)]
		if !ok {
			return nil, fmt.Errorf("cron: unknown alias %q", orig)
		}
		text = expanded
	}
	fields := strings.Fields(text)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron: expected 5 fields, got %d in %q", len(fields), orig)
	}
	s := &Schedule{expr: orig}
	var err error
	if s.minute, err = parseField(fields[0], 0, 59, nil); err != nil {
		return nil, fmt.Errorf("cron: minute field: %w", err)
	}
	if s.hour, err = parseField(fields[1], 0, 23, nil); err != nil {
		return nil, fmt.Errorf("cron: hour field: %w", err)
	}
	if s.dom, err = parseField(fields[2], 1, 31, nil); err != nil {
		return nil, fmt.Errorf("cron: day-of-month field: %w", err)
	}
	if s.month, err = parseField(fields[3], 1, 12, monthNames); err != nil {
		return nil, fmt.Errorf("cron: month field: %w", err)
	}
	if s.dow, err = parseField(fields[4], 0, 7, dowNames); err != nil {
		return nil, fmt.Errorf("cron: day-of-week field: %w", err)
	}
	// 7 is Sunday too.
	if s.dow&(1<<7) != 0 {
		s.dow |= 1 << 0
		s.dow &^= 1 << 7
	}
	s.domStar = strings.HasPrefix(fields[2], "*") || fields[2] == "?"
	s.dowStar = strings.HasPrefix(fields[4], "*") || fields[4] == "?"
	return s, nil
}

// String returns the original expression.
func (s *Schedule) String() string { return s.expr }

func parseField(field string, min, max int, names map[string]int) (uint64, error) {
	var bits uint64
	for _, part := range strings.Split(field, ",") {
		if part == "" {
			return 0, fmt.Errorf("empty list item in %q", field)
		}
		step := 1
		rangePart := part
		if strings.Contains(part, "/") {
			pieces := strings.Split(part, "/")
			if len(pieces) != 2 || pieces[1] == "" {
				return 0, fmt.Errorf("bad step in %q", part)
			}
			n, err := strconv.Atoi(pieces[1])
			if err != nil || n <= 0 {
				return 0, fmt.Errorf("step must be a positive integer in %q", part)
			}
			step = n
			rangePart = pieces[0]
			if rangePart == "" {
				return 0, fmt.Errorf("missing range before step in %q", part)
			}
		}
		var lo, hi int
		switch {
		case rangePart == "*" || rangePart == "?":
			if rangePart == "?" && step != 1 {
				return 0, fmt.Errorf("? cannot take a step in %q", part)
			}
			lo, hi = min, max
			if max == 7 {
				hi = 6 // names and plain ranges use 0-6 for days; 7 alone is Sunday
			}
		case strings.Contains(rangePart, "-"):
			pieces := strings.SplitN(rangePart, "-", 2)
			a, err := parseValue(pieces[0], names)
			if err != nil {
				return 0, err
			}
			b, err := parseValue(pieces[1], names)
			if err != nil {
				return 0, err
			}
			if a > b {
				return 0, fmt.Errorf("range start %d is after end %d in %q", a, b, part)
			}
			lo, hi = a, b
		default:
			v, err := parseValue(rangePart, names)
			if err != nil {
				return 0, err
			}
			if v < min || v > max {
				return 0, fmt.Errorf("value %d out of range %d-%d", v, min, max)
			}
			if strings.Contains(part, "/") {
				// "a/n" means from a to the maximum.
				lo, hi = v, max
				if max == 7 {
					hi = 7
				}
			} else {
				if max == 7 && v == 7 {
					bits |= 1 << 7
				} else {
					bits |= 1 << uint(v)
				}
				continue
			}
		}
		if lo < min || hi > max {
			return 0, fmt.Errorf("range %d-%d out of bounds %d-%d", lo, hi, min, max)
		}
		for v := lo; v <= hi; v += step {
			bits |= 1 << uint(v)
		}
	}
	if bits == 0 {
		return 0, fmt.Errorf("field %q matches nothing", field)
	}
	return bits, nil
}

func parseValue(tok string, names map[string]int) (int, error) {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return 0, errors.New("empty value")
	}
	if names != nil {
		if v, ok := names[strings.ToLower(tok)]; ok {
			return v, nil
		}
	}
	n, err := strconv.Atoi(tok)
	if err != nil {
		return 0, fmt.Errorf("invalid value %q", tok)
	}
	return n, nil
}

func has(bits uint64, v int) bool { return bits&(1<<uint(v)) != 0 }

// Matches reports whether the schedule fires at the minute containing t.
func (s *Schedule) Matches(t time.Time) bool {
	if !has(s.minute, t.Minute()) || !has(s.hour, t.Hour()) {
		return false
	}
	if !has(s.month, int(t.Month())) {
		return false
	}
	domOK := has(s.dom, t.Day())
	dowOK := has(s.dow, int(t.Weekday()))
	switch {
	case s.domStar && s.dowStar:
		return true
	case s.domStar:
		return dowOK
	case s.dowStar:
		return domOK
	default:
		return domOK || dowOK
	}
}

// Next returns the first time strictly after t that matches the schedule, in
// t's location. The zero time is returned when nothing matches within eight
// years (for example February 31).
func (s *Schedule) Next(t time.Time) time.Time {
	loc := t.Location()
	start := t.Truncate(time.Minute).Add(time.Minute)
	limit := start.AddDate(8, 0, 0)
	day := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, loc)
	for day.Before(limit) {
		if has(s.month, int(day.Month())) && s.dayMatches(day) {
			for h := 0; h < 24; h++ {
				if !has(s.hour, h) {
					continue
				}
				for m := 0; m < 60; m++ {
					if !has(s.minute, m) {
						continue
					}
					cand := time.Date(day.Year(), day.Month(), day.Day(), h, m, 0, 0, loc)
					// On a DST spring-forward day the wall time may not exist;
					// time.Date then shifts it to another hour. Skip such
					// candidates instead of firing at the wrong time.
					if cand.Hour() != h || cand.Minute() != m || cand.Day() != day.Day() || cand.Month() != day.Month() {
						continue
					}
					if cand.After(t) {
						return cand
					}
				}
			}
		}
		day = day.AddDate(0, 0, 1)
	}
	return time.Time{}
}

func (s *Schedule) dayMatches(day time.Time) bool {
	domOK := has(s.dom, day.Day())
	dowOK := has(s.dow, int(day.Weekday()))
	switch {
	case s.domStar && s.dowStar:
		return true
	case s.domStar:
		return dowOK
	case s.dowStar:
		return domOK
	default:
		return domOK || dowOK
	}
}
