// Package config loads the bridge's settings. Every setting has a default, so
// the smallest working file is a [lark] table with an app ID and a secret file.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/tusharmurali/tether/internal/chat"
	"github.com/tusharmurali/tether/internal/sched"
)

type Config struct {
	Lark    Lark    `toml:"lark"`
	Agent   Agent   `toml:"agent"`
	Chat    Chat    `toml:"chat"`
	Access  Access  `toml:"access"`
	Session Session `toml:"session"`
	Run     Run     `toml:"run"`
	// Chats holds settings for single chats, by chat ID.
	Chats map[string]ChatOverride `toml:"chats"`
	HTTP  HTTP                    `toml:"http"`
	// Webhook and Job are keyed by name: lower-case letters, digits, - and _.
	Webhook map[string]Webhook `toml:"webhook"`
	Job     map[string]Job     `toml:"job"`
	// Repo lists git repositories, by name, that an agent can get a
	// worktree of its own of, ready to work in.
	Repo map[string]Repo `toml:"repo"`
	// Hook names a shell command to run on an event: "message", "run_start"
	// or "run_end". The event arrives as one line of JSON on its input.
	Hook      map[string]string `toml:"hook"`
	Worktrees Worktrees         `toml:"worktrees"`
	// State is the directory for the bridge's database and lock file.
	State string `toml:"state"`
	// Timezone is the zone job times are read and shown in, such as
	// "Australia/Sydney". Empty means the system's.
	Timezone string `toml:"timezone"`
	location *time.Location
}

// Location returns the configured time zone.
func (c Config) Location() *time.Location {
	if c.location == nil {
		return time.Local
	}
	return c.location
}

type Lark struct {
	AppID         string `toml:"app_id"`
	AppSecretFile string `toml:"app_secret_file"`
	Domain        string `toml:"domain"`
}

type Agent struct {
	Command string   `toml:"command"`
	Args    []string `toml:"args"`
	Dir     string   `toml:"dir"`
	// Private lists paths, such as a tool's login directory, that each
	// sender gets a copy of their own of: an agent answering one sender finds
	// that sender's copy there, empty at first, and cannot see anyone else's.
	// A conversation is still shared: when someone else speaks in it, the
	// agent is restarted on their copies and resumes the session, so the
	// agent's own session files must not be under a private path. A run
	// nobody sent, such as a webhook's, sees the real paths. It needs
	// bubblewrap, so Linux.
	Private []string `toml:"private"`
}

// Access says who may use the bot, by sender ID.
type Access struct {
	// Talk lists who the bot answers. Empty means everyone.
	Talk []string `toml:"talk"`
	// Operate lists who may use /new, /stop, /jobs and /set; they may talk
	// as well. Empty means everyone who may talk.
	Operate []string `toml:"operate"`
}

type Chat struct {
	// Priority is how a message sent during a running turn reaches the agent:
	// "next", "now" or "later".
	Priority       string        `toml:"priority"`
	Ack            string        `toml:"ack"`
	UpdateInterval time.Duration `toml:"update_interval"`
	Settings
	// Reach lists the chats, by ID or name, that an agent may read and post
	// in besides the one it is answering.
	Reach []string `toml:"reach"`
}

// ChatOverride is one chat's own settings. What it leaves out follows [chat].
type ChatOverride struct {
	// Name is another way to refer to the chat, here and for agents.
	Name string `toml:"name"`
	Settings
}

// Settings are the settings that can also be changed from a chat or a
// thread, with /set. Package chat lists the values each can take.
type Settings struct {
	// Respond is which messages in a group are answered: "mention" for those
	// that mention the bot, "always" or "never". A direct message always is.
	Respond string `toml:"respond"`
	// Bots is which messages from other bots are answered: "ignore" for
	// none, or "mention" for those that mention the bot.
	Bots string `toml:"bots"`
	// Style is what a reply is: "card" for a card that fills in as the agent
	// works, or "agent" for Lark's own display of an agent at work, followed
	// by a card with the answer.
	Style string `toml:"style"`
	// Steps is whether a reply lists the agent's tool calls: "open",
	// "collapsed" for a list that opens when clicked, or "off".
	Steps string `toml:"steps"`
	// Reasoning is the same for the agent's reasoning.
	Reasoning string `toml:"reasoning"`
	// Footer is whether a finished reply says how long the run took and
	// what it used: "on" or "off".
	Footer string `toml:"footer"`
	// Streaming is whether Lark types an answer out as it is written: "on"
	// or "off". Lark does not report a button pressed on a card that is
	// streaming, so a reply that streams has no stop button; /stop works.
	Streaming string `toml:"streaming"`
}

// Map returns the value of each of chat.Settings, by name.
func (s Settings) Map() map[string]string {
	return map[string]string{"respond": s.Respond, "bots": s.Bots, "style": s.Style, "steps": s.Steps,
		"reasoning": s.Reasoning, "footer": s.Footer, "streaming": s.Streaming}
}

// HTTP is the listener for webhooks. It is off unless Listen is set.
type HTTP struct {
	Listen string `toml:"listen"` // such as "127.0.0.1:8787"
}

// Webhook wakes the agent in a chat when a signed request arrives at
// /webhook/<name>.
type Webhook struct {
	Chat       string `toml:"chat"`        // by ID or name
	SecretFile string `toml:"secret_file"` // signs each request; see package trigger
	Prompt     string `toml:"prompt"`      // what the agent is told; the request's body follows it
	Fresh      bool   `toml:"fresh"`       // each run starts without the chat's history
}

// Job runs a prompt in a chat on a schedule.
type Job struct {
	Chat     string `toml:"chat"`     // by ID or name
	Schedule string `toml:"schedule"` // "every 2h" or "cron 0 9 * * 1-5"
	Prompt   string `toml:"prompt"`
	Fresh    bool   `toml:"fresh"` // each run starts without the chat's history
	// Gate is a shell command run when the job is due. The agent is run only
	// if it fails, and is shown what it printed.
	Gate string `toml:"gate"`
}

// Repo is a git repository agents work in. Each conversation that asks gets
// its own worktree of it.
type Repo struct {
	Path string `toml:"path"`
	// Base is what a worktree starts at. The default is "origin/HEAD".
	Base string `toml:"base"`
	// Prepare is a shell command run in each new worktree, such as the
	// install of its dependencies.
	Prepare string `toml:"prepare"`
	// Spare is how many worktrees are kept prepared ahead of need. With
	// none, a worktree is made and prepared when it is asked for.
	Spare int `toml:"spare"`
}

type Worktrees struct {
	// Dir is where worktrees are made. The default is inside State.
	Dir string `toml:"dir"`
	// Keep is how long a worktree outlives its conversation's last use. One
	// with uncommitted changes is never removed. Zero keeps them all.
	Keep time.Duration `toml:"keep"`
	// MinFreeGB stops spares being made while the disk has less free.
	MinFreeGB int `toml:"min_free_gb"`
}

// ChatID resolves a chat given by ID or name.
func (c Config) ChatID(ref string) string {
	for id, chat := range c.Chats {
		if chat.Name == ref {
			return id
		}
	}
	return ref
}

// Session sets how long agent processes and their sessions are kept. A zero
// value turns that limit off.
type Session struct {
	// Idle is how long an agent process stays warm after its last turn. The
	// next message after that resumes the session in a new process.
	Idle time.Duration `toml:"idle"`
	// MaxWarm is the most idle agent processes kept; the longest idle is
	// closed first.
	MaxWarm int `toml:"max_warm"`
	// Rotate starts a fresh agent session for a conversation that has been
	// quiet this long.
	Rotate time.Duration `toml:"rotate"`
}

// Run limits a single run. A zero value turns that limit off.
type Run struct {
	Timeout     time.Duration `toml:"timeout"`      // the longest a run may take
	IdleTimeout time.Duration `toml:"idle_timeout"` // the longest a run may go without output
	// Drain is how long running turns get to finish when the bridge is asked
	// to stop.
	Drain time.Duration `toml:"drain"`
}

// Default returns the settings used where the file says nothing.
func Default() Config {
	return Config{
		Agent: Agent{Command: "claude", Dir: "~"},
		Chat: Chat{Priority: "next", Ack: "OnIt", UpdateInterval: 300 * time.Millisecond,
			Settings: Settings{Respond: "mention", Bots: "ignore", Style: "card", Steps: "open", Reasoning: "off", Footer: "off", Streaming: "off"}},
		Session:   Session{Idle: 30 * time.Minute, MaxWarm: 8},
		Run:       Run{Drain: 5 * time.Minute},
		Worktrees: Worktrees{Keep: 72 * time.Hour},
		State:     "~/.local/state/tether",
	}
}

// Load reads the file at path over the defaults and checks the result.
func Load(path string) (Config, error) {
	c := Default()
	meta, err := toml.DecodeFile(path, &c)
	if err != nil {
		return c, err
	}
	if unknown := meta.Undecoded(); len(unknown) > 0 {
		return c, fmt.Errorf("%s: unknown setting %q", path, unknown[0].String())
	}
	for _, p := range []*string{&c.Lark.AppSecretFile, &c.Agent.Dir, &c.State, &c.Worktrees.Dir} {
		if *p, err = expand(*p); err != nil {
			return c, err
		}
	}
	if c.Worktrees.Dir == "" {
		c.Worktrees.Dir = filepath.Join(c.State, "worktrees")
	}
	for n, repo := range c.Repo {
		if repo.Path, err = expand(repo.Path); err != nil {
			return c, err
		}
		if repo.Base == "" {
			repo.Base = "origin/HEAD"
		}
		c.Repo[n] = repo
	}
	for i := range c.Agent.Private {
		if c.Agent.Private[i], err = expand(c.Agent.Private[i]); err != nil {
			return c, err
		}
		if p := c.Agent.Private[i]; !filepath.IsAbs(p) {
			return c, fmt.Errorf("%s: agent.private: %q is not an absolute path", path, p)
		}
	}
	for n, hook := range c.Webhook {
		if hook.SecretFile, err = expand(hook.SecretFile); err != nil {
			return c, err
		}
		c.Webhook[n] = hook
	}
	if c.Timezone != "" {
		if c.location, err = time.LoadLocation(c.Timezone); err != nil {
			return c, fmt.Errorf("%s: timezone: %v", path, err)
		}
	}
	if err := c.check(); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	switch {
	case c.Lark.AppID == "":
		return c, fmt.Errorf("%s: lark.app_id is not set", path)
	case c.Lark.AppSecretFile == "":
		return c, fmt.Errorf("%s: lark.app_secret_file is not set", path)
	case c.Chat.Priority != "next" && c.Chat.Priority != "now" && c.Chat.Priority != "later":
		return c, fmt.Errorf("%s: chat.priority is %q; it must be next, now or later", path, c.Chat.Priority)
	}
	return c, nil
}

var name = regexp.MustCompile(`^[a-z0-9_-]+$`)

// check validates the settings added on top of the smallest config.
func (c Config) check() error {
	for key, allowed := range chat.Settings {
		if v := c.Chat.Settings.Map()[key]; !slices.Contains(allowed, v) {
			return fmt.Errorf("chat.%s is %q; it must be one of: %s", key, v, strings.Join(allowed, ", "))
		}
	}
	for event := range c.Hook {
		if !slices.Contains([]string{"message", "run_start", "run_end"}, event) {
			return fmt.Errorf("hook.%s: there is no such event; there are message, run_start and run_end", event)
		}
	}
	names := map[string]bool{}
	for id, own := range c.Chats {
		for key, allowed := range chat.Settings {
			// An empty setting follows [chat].
			if v := own.Settings.Map()[key]; v != "" && !slices.Contains(allowed, v) {
				return fmt.Errorf("chats.%s.%s is %q; it must be one of: %s", id, key, v, strings.Join(allowed, ", "))
			}
		}
		if own.Name != "" && names[own.Name] {
			return fmt.Errorf("two chats are named %q", own.Name)
		}
		names[own.Name] = true
	}
	for n, hook := range c.Webhook {
		switch {
		case !name.MatchString(n):
			return fmt.Errorf("webhook name %q may hold only lower-case letters, digits, - and _", n)
		case c.HTTP.Listen == "":
			return fmt.Errorf("webhook.%s needs http.listen to be set", n)
		case hook.Chat == "" || hook.SecretFile == "" || hook.Prompt == "":
			return fmt.Errorf("webhook.%s needs chat, secret_file and prompt", n)
		}
	}
	for n, repo := range c.Repo {
		switch {
		case !name.MatchString(n):
			return fmt.Errorf("repo name %q may hold only lower-case letters, digits, - and _", n)
		case !filepath.IsAbs(repo.Path):
			return fmt.Errorf("repo.%s.path must be set, to an absolute path", n)
		case repo.Spare < 0:
			return fmt.Errorf("repo.%s.spare is negative", n)
		}
	}
	for n, job := range c.Job {
		switch {
		case !name.MatchString(n):
			return fmt.Errorf("job name %q may hold only lower-case letters, digits, - and _", n)
		case job.Chat == "" || job.Prompt == "":
			return fmt.Errorf("job.%s needs chat, schedule and prompt", n)
		case !strings.HasPrefix(job.Schedule, "every ") && !strings.HasPrefix(job.Schedule, "cron "):
			return fmt.Errorf("job.%s.schedule is %q; it must start with every or cron", n, job.Schedule)
		}
		if _, err := sched.Parse(job.Schedule, time.Now(), c.Location()); err != nil {
			return fmt.Errorf("job.%s.schedule: %w", n, err)
		}
	}
	return nil
}

// Secret reads the app secret.
func (l Lark) Secret() (string, error) { return secret(l.AppSecretFile) }

// Secret reads the secret that signs the webhook's requests.
func (w Webhook) Secret() (string, error) { return secret(w.SecretFile) }

// secret reads a secret from a file, refusing one other users can read.
func secret(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s is readable by other users; run: chmod 600 %s", path, path)
	}
	b, err := os.ReadFile(path)
	if s := strings.TrimSpace(string(b)); err != nil || s != "" {
		return s, err
	}
	return "", fmt.Errorf("%s is empty", path)
}

// expand resolves a leading ~ to the home directory.
func expand(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, path[1:]), nil
}
