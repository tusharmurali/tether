package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tusharmurali/tether/internal/chat"
	"github.com/tusharmurali/tether/internal/sched"
	"github.com/tusharmurali/tether/internal/store"
)

// keepTime runs each job when it is due, and passes on prompts from outside
// the chat, until ctx ends or a drain begins. A job an agent set that came due
// while the bridge was down runs once, at the start.
func (m *Manager) keepTime(ctx context.Context) {
	daily := time.NewTicker(24 * time.Hour)
	defer daily.Stop()
	for {
		jobs, err := m.store.Jobs("")
		if err != nil {
			m.log.Error("load jobs", "err", err)
		}
		var first time.Time
		for _, j := range jobs {
			if !j.Next.IsZero() && !j.Next.After(time.Now()) {
				j.Next = m.fire(ctx, j)
			}
			if !j.Next.IsZero() && (first.IsZero() || j.Next.Before(first)) {
				first = j.Next
			}
		}
		var wake <-chan time.Time
		if !first.IsZero() {
			wake = time.After(time.Until(first))
		}
		select {
		case <-ctx.Done():
			return
		case <-m.draining:
			return
		case req := <-m.woken:
			m.dispatch(ctx, req)
		case now := <-daily.C:
			m.prune(now)
		case <-m.poke:
		case <-wake:
		}
	}
}

// fire has a due job run, and returns when it is due next: the zero time if
// never or not until someone resumes it.
func (m *Manager) fire(ctx context.Context, j store.Job) time.Time {
	now := time.Now()
	s, err := sched.Parse(j.Schedule, now, m.cfg().Location)
	var origin chat.Message
	if err == nil {
		err = json.Unmarshal(j.Origin, &origin)
	}
	if err != nil {
		m.log.Error("unreadable job paused", "job", j.ID, "err", err)
		if _, err := m.store.SetJobNext(j.Scope, j.ID, time.Time{}); err != nil {
			m.log.Error("pause job", "job", j.ID, "err", err)
		}
		return time.Time{}
	}
	req := request{
		// Named after the time it was due, so a run is never recorded twice.
		ID:    fmt.Sprintf("job-%d-%d", j.ID, j.Next.UnixMilli()),
		Scope: j.Scope,
		Msg:   origin,
		Text:  fmt.Sprintf("[Job #%d, scheduled %q, is due.]\n\n%s", j.ID, j.Schedule, j.Prompt),
		Fresh: j.Fresh, Unasked: true, Scheduled: true,
	}
	if j.Fresh {
		req.Scope += "#job" + strconv.FormatInt(j.ID, 10) // away from the conversation's own session
	}
	m.submit(ctx, req)

	next, again := s.Next(now, true)
	if !again {
		_, err = m.store.DeleteJob(j.Scope, j.ID)
		next = time.Time{}
	} else {
		_, err = m.store.SetJobNext(j.Scope, j.ID, next)
	}
	if err != nil {
		m.log.Error("reschedule job", "job", j.ID, "err", err)
	}
	return next
}

// addJob saves a job for the conversation the origin message is in.
func (m *Manager) addJob(origin chat.Message, schedule, prompt string, fresh bool) (string, error) {
	now := time.Now()
	s, err := sched.Parse(schedule, now, m.cfg().Location)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(prompt) == "" {
		return "", errors.New("the job has no prompt")
	}
	body, _ := json.Marshal(origin)
	j := store.Job{Scope: origin.Scope(), Origin: body, Schedule: s.String(), Prompt: prompt, Fresh: fresh}
	j.Next, _ = s.Next(now, false)
	if j.ID, err = m.store.AddJob(j); err != nil {
		return "", err
	}
	m.nudge()
	return "Added " + m.describe(j), nil
}

// listJobs describes a conversation's jobs, one per line.
func (m *Manager) listJobs(scope string) (string, error) {
	jobs, err := m.store.Jobs(scope)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, j := range jobs {
		lines = append(lines, m.describe(j))
	}
	if len(lines) == 0 {
		return "No jobs.", nil
	}
	return strings.Join(lines, "\n"), nil
}

// changeJob pauses, resumes or cancels one of a conversation's jobs.
func (m *Manager) changeJob(scope, verb string, id int64) (string, error) {
	var found bool
	var err error
	switch verb {
	case "cancel":
		found, err = m.store.DeleteJob(scope, id)
	case "pause":
		found, err = m.store.SetJobNext(scope, id, time.Time{})
	case "resume":
		var jobs []store.Job
		if jobs, err = m.store.Jobs(scope); err != nil {
			return "", err
		}
		for _, j := range jobs {
			if j.ID != id {
				continue
			}
			now := time.Now()
			s, err := sched.Parse(j.Schedule, now, m.cfg().Location)
			if err != nil {
				return "", err
			}
			next, _ := s.Next(now, false)
			found, err = m.store.SetJobNext(scope, id, next)
			if err != nil {
				return "", err
			}
		}
	default:
		return "", fmt.Errorf("%q is not something to do to a job; use pause, resume or cancel", verb)
	}
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("this conversation has no job #%d", id)
	}
	m.nudge()
	return map[string]string{"cancel": "Cancelled", "pause": "Paused", "resume": "Resumed"}[verb] + " job #" + strconv.FormatInt(id, 10) + ".", nil
}

// nudge has keepTime look at the jobs again.
func (m *Manager) nudge() {
	select {
	case m.poke <- struct{}{}:
	default:
	}
}

// describe writes a job as one line.
func (m *Manager) describe(j store.Job) string {
	when := "paused"
	if !j.Next.IsZero() {
		when = "next " + j.Next.In(m.cfg().Location).Format("2 Jan 3:04 pm")
	}
	schedule := j.Schedule
	if _, err := time.Parse(time.RFC3339, schedule); err == nil {
		schedule = "once"
	}
	if j.Fresh {
		schedule += ", fresh session"
	}
	return fmt.Sprintf("#%d · %s · %s · %s", j.ID, schedule, when, clip(j.Prompt))
}

// clip puts a prompt on one line of at most 80 characters.
func clip(prompt string) string {
	r := []rune(strings.Join(strings.Fields(prompt), " "))
	if len(r) > 80 {
		r = append(r[:80], '…')
	}
	return string(r)
}

// jobsCommand answers "/jobs ..." typed in a conversation.
func (m *Manager) jobsCommand(scope, args string) string {
	fields := strings.Fields(args)
	var out string
	var err error
	switch len(fields) {
	case 0:
		out, err = m.listJobs(scope)
	case 2:
		id, bad := strconv.ParseInt(strings.TrimPrefix(fields[1], "#"), 10, 64)
		if bad != nil {
			return fmt.Sprintf("%q is not a job number.", fields[1])
		}
		out, err = m.changeJob(scope, fields[0], id)
	default:
		return "Use /jobs, or /jobs pause, resume or cancel followed by a job number."
	}
	if err != nil {
		return upperFirst(err.Error()) + "."
	}
	return out
}

func upperFirst(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 {
		return s
	}
	return string(unicode.ToUpper(r)) + s[n:]
}

// The methods below are what a running agent process may ask of the bridge.
// Its token ties each call to the conversation it is working for.

var errToken = errors.New("this is not a running agent's token; the command works only inside a run started by the bridge")

func (m *Manager) origin(token string) (chat.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.tokens[token]
	if a == nil || token == "" {
		return chat.Message{}, errToken
	}
	return a.origin, nil
}

func (m *Manager) AddJob(token, schedule, prompt string, fresh bool) (string, error) {
	origin, err := m.origin(token)
	if err != nil {
		return "", err
	}
	return m.addJob(origin, schedule, prompt, fresh)
}

func (m *Manager) ListJobs(token string) (string, error) {
	origin, err := m.origin(token)
	if err != nil {
		return "", err
	}
	return m.listJobs(origin.Scope())
}

func (m *Manager) ChangeJob(token, verb string, id int64) (string, error) {
	origin, err := m.origin(token)
	if err != nil {
		return "", err
	}
	return m.changeJob(origin.Scope(), verb, id)
}
