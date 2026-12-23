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
//	2026-01-31T09:00:00+11:00    once, at that moment (RFC 3339)
//	0 9 * * 1-5                  by a five-field cron expression
//	@every 2h                    again and again, that far apart
type Schedule struct {
	at   time.Time
	cron cron.Schedule // one that repeats
	text string
}

// Parse reads a schedule. A cron expression is taken to be in loc. A length
// of time such as "10m" is accepted for once, that far from now, and stored
// as the moment it names.
func Parse(text string, now time.Time, loc *time.Location) (Schedule, error) {
	text = strings.TrimSpace(text)
	if d, err := time.ParseDuration(text); err == nil && d >= 0 {
		return once(now.Add(d)), nil
	}
	if t, err := time.Parse(time.RFC3339, text); err == nil {
		return once(t), nil
	}
	c, err := cron.ParseStandard("CRON_TZ=" + loc.String() + " " + text)
	if err != nil {
		return Schedule{}, fmt.Errorf("%q is not a length of time (10m), an RFC 3339 time (2026-01-31T09:00:00+11:00) or a cron expression (0 9 * * 1-5, @every 2h): %v", text, err)
	}
	first := c.Next(now)
	if first.IsZero() {
		return Schedule{}, fmt.Errorf("%q never comes", text)
	}
	if c.Next(first).Sub(first) < time.Minute {
		return Schedule{}, fmt.Errorf("%q runs more than once a minute", text)
	}
	return Schedule{cron: c, text: text}, nil
}

func once(t time.Time) Schedule {
	return Schedule{at: t, text: t.Format(time.RFC3339)}
}

func (s Schedule) String() string { return s.text }

// Next returns the first time the job is due after the given moment. A job
// that runs once is due at its time however late it is, and reports false
// once that run is behind it.
func (s Schedule) Next(after time.Time, ran bool) (time.Time, bool) {
	if s.cron != nil {
		return s.cron.Next(after), true
	}
	return s.at, !ran
}
