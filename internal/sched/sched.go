// Package sched works out when a job is next due.
package sched

import (
	"fmt"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// Schedule says when a job runs. Its text form is what users write and what
// is stored:
//
//	at 2026-01-31T09:00:00+11:00    once, at that moment
//	every 2h                        again and again, that far apart
//	cron 0 9 * * 1-5                by a five-field cron expression
type Schedule struct {
	at    time.Time
	every time.Duration
	cron  cron.Schedule
	text  string
}

// Parse reads a schedule. A cron expression, and a time written without a
// zone ("2026-01-31 09:00"), are taken to be in loc. "in 10m" is accepted for
// a time that far from now, and stored as the moment it names.
func Parse(text string, now time.Time, loc *time.Location) (Schedule, error) {
	kind, rest, _ := strings.Cut(strings.TrimSpace(text), " ")
	rest = strings.TrimSpace(rest)
	switch kind {
	case "in":
		d, err := time.ParseDuration(rest)
		if err != nil || d < 0 {
			return Schedule{}, fmt.Errorf("%q is not a length of time such as 10m or 2h", rest)
		}
		return once(now.Add(d)), nil
	case "at":
		if t, err := time.Parse(time.RFC3339, rest); err == nil {
			return once(t), nil
		}
		t, err := time.ParseInLocation("2006-01-02 15:04", rest, loc)
		if err != nil {
			return Schedule{}, fmt.Errorf("%q is not a time such as 2026-01-31 09:00 or 2026-01-31T09:00:00+11:00", rest)
		}
		return once(t), nil
	case "every":
		d, err := time.ParseDuration(rest)
		if err != nil || d < time.Minute {
			return Schedule{}, fmt.Errorf("%q is not a length of time of a minute or more, such as 30m or 2h", rest)
		}
		return Schedule{every: d, text: "every " + rest}, nil
	case "cron":
		c, err := cron.ParseStandard("CRON_TZ=" + loc.String() + " " + rest)
		if err != nil {
			return Schedule{}, fmt.Errorf("%q is not a five-field cron expression: %v", rest, err)
		}
		return Schedule{cron: c, text: "cron " + rest}, nil
	}
	return Schedule{}, fmt.Errorf("a schedule starts with in, at, every or cron; got %q", text)
}

func once(t time.Time) Schedule {
	return Schedule{at: t, text: "at " + t.Format(time.RFC3339)}
}

func (s Schedule) String() string { return s.text }

// Next returns the first time the job is due after the given moment. A job
// that runs once is due at its time however late it is, and reports false
// once that run is behind it.
func (s Schedule) Next(after time.Time, ran bool) (time.Time, bool) {
	switch {
	case s.cron != nil:
		return s.cron.Next(after), true
	case s.every > 0:
		return after.Add(s.every), true
	}
	return s.at, !ran
}
