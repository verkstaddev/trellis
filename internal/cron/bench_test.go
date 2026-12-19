package cron

import (
	"testing"
	"time"
)

func BenchmarkParseNext(b *testing.B) {
	start := time.Date(2026, 3, 1, 8, 7, 0, 0, time.UTC)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		s, err := Parse("*/5 9-17 * * 1-5")
		if err != nil {
			b.Fatal(err)
		}
		if next := s.Next(start); next.IsZero() {
			b.Fatal("no next run")
		}
	}
}

func BenchmarkMatches(b *testing.B) {
	s, err := Parse("0,30 9-17 * * 1-5")
	if err != nil {
		b.Fatal(err)
	}
	t := time.Date(2026, 3, 2, 9, 30, 0, 0, time.UTC) // Monday 09:30
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if !s.Matches(t) {
			b.Fatal("expected a match")
		}
	}
}
