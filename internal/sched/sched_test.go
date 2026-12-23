package sched

import (
	"strings"
	"testing"
	"time"
)

func TestParseAndNext(t *testing.T) {
	sydney, err := time.LoadLocation("Australia/Sydney")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 17, 16, 0, 0, 0, sydney) // a Thursday

	for text, want := range map[string]struct {
		stored string
		next   time.Time
	}{
		"90m":                       {"2026-12-17T17:30:00+11:00", now.Add(90 * time.Minute)},
		"2026-12-18T09:00:00+08:00": {"2026-12-18T09:00:00+08:00", time.Date(2026, 12, 18, 12, 0, 0, 0, sydney)},
		"@every 2h":                 {"@every 2h", now.Add(2 * time.Hour)},
		"0 9 * * 1-5":               {"0 9 * * 1-5", time.Date(2026, 12, 18, 9, 0, 0, 0, sydney)},
	} {
		s, err := Parse(text, now, sydney)
		if err != nil {
			t.Errorf("Parse(%q): %v", text, err)
			continue
		}
		next, ok := s.Next(now, false)
		if s.String() != want.stored || !ok || !next.Equal(want.next) {
			t.Errorf("Parse(%q) = %q, next %v %v; want %q, next %v", text, s, next, ok, want.stored, want.next)
		}
		// The stored form reads back as the same schedule, in any zone's "now".
		again, err := Parse(s.String(), now.Add(time.Hour), sydney)
		if n, _ := again.Next(now, false); err != nil || !n.Equal(next) {
			t.Errorf("Parse(%q) round trip: next %v, %v; want %v", s, n, err, next)
		}
	}

	// A cron job follows its own zone, not the zone of the clock it is asked with.
	s, _ := Parse("0 9 * * *", now, sydney)
	if next, _ := s.Next(now.UTC(), false); !next.Equal(time.Date(2026, 12, 18, 9, 0, 0, 0, sydney)) {
		t.Errorf("cron next from a UTC clock = %v", next)
	}
	// A one-off job is due once, however late.
	s, _ = Parse("1m", now, sydney)
	if next, ok := s.Next(now.Add(time.Hour), false); !ok || !next.Equal(now.Add(time.Minute)) {
		t.Errorf("late one-off: %v %v", next, ok)
	}
	if _, ok := s.Next(now, true); ok {
		t.Error("a one-off job is due again after it ran")
	}

	for text, want := range map[string]string{
		"soon":             "is not a length of time",
		"2026-12-18 09:00": "is not a length of time",
		"@every 10s":       "more than once a minute",
		"0 0 30 2 *":       "never comes",
		"* * * * * *":      "is not a length of time",
	} {
		if _, err := Parse(text, now, sydney); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q) error = %v, want it to mention %q", text, err, want)
		}
	}
}
