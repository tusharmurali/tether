// Package store keeps the bridge's durable state in one SQLite file.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

// migrations bring a database up to date, one after another. A database
// records how many it has had, so only ever add to the end.
var migrations = []string{`
CREATE TABLE sessions (
	scope         TEXT PRIMARY KEY,
	agent_session TEXT NOT NULL,
	used_at       INTEGER NOT NULL
) STRICT;
CREATE TABLE inbox (
	id          TEXT PRIMARY KEY,
	scope       TEXT NOT NULL,
	message     BLOB NOT NULL,
	received_at INTEGER NOT NULL,
	started_at  INTEGER,
	done_at     INTEGER
) STRICT;
CREATE TABLE jobs (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	scope      TEXT NOT NULL,
	origin     BLOB NOT NULL,
	schedule   TEXT NOT NULL,
	prompt     TEXT NOT NULL,
	fresh      INTEGER NOT NULL,
	next_at    INTEGER,
	created_at INTEGER NOT NULL
) STRICT;
CREATE TABLE worktrees (
	path    TEXT PRIMARY KEY,
	repo    TEXT NOT NULL,
	scope   TEXT,             -- the conversation it is leased to; NULL for a spare
	ready   INTEGER NOT NULL, -- it has been prepared
	used_at INTEGER NOT NULL
) STRICT;
CREATE TABLE settings (
	scope TEXT NOT NULL,
	key   TEXT NOT NULL,
	value TEXT NOT NULL,
	PRIMARY KEY (scope, key)
) STRICT;
`}

// Store is the database. It is safe for concurrent use.
type Store struct{ db *sql.DB }

// Open opens the database at path, creating it if needed.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	// One connection: SQLite allows one writer, and the bridge's writes are tiny.
	db.SetMaxOpenConns(1)
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &Store{db}, nil
}

func migrate(db *sql.DB) error {
	var done int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&done); err != nil {
		return err
	}
	if done > len(migrations) {
		return errors.New("the database was made by a newer version of the bridge")
	}
	for ; done < len(migrations); done++ {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.Exec(migrations[done]); err != nil {
			return err
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, done+1)); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// Prune forgets what is too old to matter: requests finished over a week
// ago, kept until then to recognise one delivered twice, and agent sessions
// unused for 30 days, which is as long as Claude Code keeps them.
func (s *Store) Prune(now time.Time) error {
	_, err := s.db.Exec(`DELETE FROM inbox WHERE done_at < ?`, now.AddDate(0, 0, -7).UnixMilli())
	if err == nil {
		_, err = s.db.Exec(`DELETE FROM sessions WHERE used_at < ?`, now.AddDate(0, 0, -30).UnixMilli())
	}
	return err
}

func (s *Store) Close() error { return s.db.Close() }

// Session returns the agent session saved for a scope and when it was last
// used, or "" if there is none.
func (s *Store) Session(scope string) (id string, used time.Time, err error) {
	var at int64
	err = s.db.QueryRow(`SELECT agent_session, used_at FROM sessions WHERE scope = ?`, scope).Scan(&id, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, nil
	}
	return id, time.UnixMilli(at), err
}

// SetSession saves the agent session for a scope as used now.
func (s *Store) SetSession(scope, id string) error {
	_, err := s.db.Exec(`INSERT INTO sessions (scope, agent_session, used_at) VALUES (?, ?, ?)
		ON CONFLICT (scope) DO UPDATE SET agent_session = excluded.agent_session, used_at = excluded.used_at`,
		scope, id, time.Now().UnixMilli())
	return err
}

// ClearSession forgets the agent session for a scope.
func (s *Store) ClearSession(scope string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE scope = ?`, scope)
	return err
}

// Accept records an incoming message and reports whether it is new. Chat
// platforms deliver a message more than once, so every message passes through here.
func (s *Store) Accept(id, scope string, message []byte) (bool, error) {
	return changed(s.db.Exec(`INSERT INTO inbox (id, scope, message, received_at) VALUES (?, ?, ?, ?) ON CONFLICT (id) DO NOTHING`,
		id, scope, message, time.Now().UnixMilli()))
}

// Start marks a message as handed to the agent.
func (s *Store) Start(id string) error {
	_, err := s.db.Exec(`UPDATE inbox SET started_at = ? WHERE id = ?`, time.Now().UnixMilli(), id)
	return err
}

// Finish marks a message as answered.
func (s *Store) Finish(id string) error {
	_, err := s.db.Exec(`UPDATE inbox SET done_at = ? WHERE id = ?`, time.Now().UnixMilli(), id)
	return err
}

// Unfinished is a message that was accepted and never answered.
type Unfinished struct {
	Message []byte
	Started bool // it had been handed to the agent
}

// Unfinished returns the unanswered messages, oldest first.
func (s *Store) Unfinished() ([]Unfinished, error) {
	rows, err := s.db.Query(`SELECT message, started_at IS NOT NULL FROM inbox WHERE done_at IS NULL ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Unfinished
	for rows.Next() {
		var u Unfinished
		if err := rows.Scan(&u.Message, &u.Started); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// Job is a prompt to run later or on a schedule.
type Job struct {
	ID       int64
	Scope    string // the conversation it belongs to
	Origin   []byte // the message that set it, which its runs reply to
	Schedule string // in the form package sched reads
	Prompt   string
	Fresh    bool      // each run starts a new agent session
	Next     time.Time // when it is next due; zero while paused
}

// AddJob saves a new job and returns its ID.
func (s *Store) AddJob(j Job) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO jobs (scope, origin, schedule, prompt, fresh, next_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		j.Scope, j.Origin, j.Schedule, j.Prompt, j.Fresh, j.Next.UnixMilli(), time.Now().UnixMilli())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// Jobs returns the jobs of one conversation, or of every conversation if
// scope is empty, in the order they were added.
func (s *Store) Jobs(scope string) ([]Job, error) {
	rows, err := s.db.Query(`SELECT id, scope, origin, schedule, prompt, fresh, next_at FROM jobs
		WHERE scope = ?1 OR ?1 = '' ORDER BY id`, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		var j Job
		var next sql.NullInt64
		if err := rows.Scan(&j.ID, &j.Scope, &j.Origin, &j.Schedule, &j.Prompt, &j.Fresh, &next); err != nil {
			return nil, err
		}
		if next.Valid {
			j.Next = time.UnixMilli(next.Int64)
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// SetJobNext changes when a conversation's job is next due; the zero time
// pauses it. It reports whether the conversation has that job.
func (s *Store) SetJobNext(scope string, id int64, next time.Time) (bool, error) {
	var at any
	if !next.IsZero() {
		at = next.UnixMilli()
	}
	return changed(s.db.Exec(`UPDATE jobs SET next_at = ? WHERE id = ? AND scope = ?`, at, id, scope))
}

// DeleteJob removes a conversation's job and reports whether it had it.
func (s *Store) DeleteJob(scope string, id int64) (bool, error) {
	return changed(s.db.Exec(`DELETE FROM jobs WHERE id = ? AND scope = ?`, id, scope))
}

func changed(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Worktree is a git worktree the bridge made.
type Worktree struct {
	Path  string
	Repo  string // the name of the repository it belongs to
	Scope string // the conversation it is leased to, or "" for a spare
}

// AddWorktree records a worktree that is not yet ready.
func (s *Store) AddWorktree(w Worktree) error {
	_, err := s.db.Exec(`INSERT INTO worktrees (path, repo, scope, ready, used_at) VALUES (?, ?, nullif(?, ''), 0, ?)`,
		w.Path, w.Repo, w.Scope, time.Now().UnixMilli())
	return err
}

func (s *Store) ReadyWorktree(path string) error {
	_, err := s.db.Exec(`UPDATE worktrees SET ready = 1 WHERE path = ?`, path)
	return err
}

func (s *Store) DeleteWorktree(path string) error {
	_, err := s.db.Exec(`DELETE FROM worktrees WHERE path = ?`, path)
	return err
}

// SpareWorktrees counts a repository's worktrees that no conversation has.
func (s *Store) SpareWorktrees(repo string) (n int, err error) {
	err = s.db.QueryRow(`SELECT count(*) FROM worktrees WHERE repo = ? AND scope IS NULL`, repo).Scan(&n)
	return n, err
}

// LeaseWorktree returns the worktree of a repository that a conversation
// has, noting that it was used now. If it has none it is given a ready spare,
// and fresh is true. The path is "" if there is no spare either.
func (s *Store) LeaseWorktree(scope, repo string) (path string, fresh bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	err = tx.QueryRow(`UPDATE worktrees SET used_at = ? WHERE scope = ? AND repo = ? AND ready = 1 RETURNING path`,
		now, scope, repo).Scan(&path)
	if fresh = errors.Is(err, sql.ErrNoRows); fresh {
		err = tx.QueryRow(`UPDATE worktrees SET scope = ?, used_at = ? WHERE path =
			(SELECT path FROM worktrees WHERE repo = ? AND scope IS NULL AND ready = 1 LIMIT 1) RETURNING path`,
			scope, now, repo).Scan(&path)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return path, fresh, tx.Commit()
}

// UnreadyWorktrees lists the worktrees whose preparation never finished.
func (s *Store) UnreadyWorktrees() ([]Worktree, error) {
	return s.worktrees(`SELECT path, repo, coalesce(scope, '') FROM worktrees WHERE ready = 0`)
}

// StaleWorktrees lists the leased worktrees that have not been used since
// the given time, by a lease or by their conversation.
func (s *Store) StaleWorktrees(since time.Time) ([]Worktree, error) {
	return s.worktrees(`SELECT w.path, w.repo, w.scope FROM worktrees w LEFT JOIN sessions s ON s.scope = w.scope
		WHERE w.scope IS NOT NULL AND max(w.used_at, coalesce(s.used_at, 0)) < ?`, since.UnixMilli())
}

func (s *Store) worktrees(query string, args ...any) ([]Worktree, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Worktree
	for rows.Next() {
		var w Worktree
		if err := rows.Scan(&w.Path, &w.Repo, &w.Scope); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// SetSetting saves a setting's value for a scope. An empty value removes it.
func (s *Store) SetSetting(scope, key, value string) error {
	if value == "" {
		_, err := s.db.Exec(`DELETE FROM settings WHERE scope = ? AND key = ?`, scope, key)
		return err
	}
	_, err := s.db.Exec(`INSERT INTO settings (scope, key, value) VALUES (?, ?, ?)
		ON CONFLICT (scope, key) DO UPDATE SET value = excluded.value`, scope, key, value)
	return err
}

// Settings returns every saved setting, by scope and then key.
func (s *Store) Settings() (map[string]map[string]string, error) {
	rows, err := s.db.Query(`SELECT scope, key, value FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]string{}
	for rows.Next() {
		var scope, key, value string
		if err := rows.Scan(&scope, &key, &value); err != nil {
			return nil, err
		}
		if out[scope] == nil {
			out[scope] = map[string]string{}
		}
		out[scope][key] = value
	}
	return out, rows.Err()
}
