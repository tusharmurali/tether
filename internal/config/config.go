// Package config loads the bridge's settings. Every setting has a default, so
// the smallest working file is a [lark] table with an app ID and a secret file.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/tusharmurali/tether/internal/chat"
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
	Icons         Icons  `toml:"icons"`
}

// Icons are the paths of images shown in place of Lark's icons on a reply's
// steps: for a call that returned, one that has not yet, and one that failed.
type Icons struct {
	Done    string `toml:"done"`
	Running string `toml:"running"`
	Failed  string `toml:"failed"`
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
	// agent's own session files must not be under a private path. It needs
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
	Done           string        `toml:"done"`
	UpdateInterval time.Duration `toml:"update_interval"`
	Settings
}

// ChatOverride is one chat's own settings. What it leaves out follows [chat].
type ChatOverride struct {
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
	// Steps is whether a reply lists the agent's tool calls: "off", "open",
	// or "collapsed" for a list that closes when the run ends and opens when
	// clicked.
	Steps string `toml:"steps"`
	// Notes is where what the agent wrote on the way to its answer is shown:
	// "steps" for among the steps, or "answer" for as part of the answer.
	Notes string `toml:"notes"`
	// Inputs is whether each tool call is listed with what the agent passed
	// it, as the agent wrote it: "on", or "off", which lists the tool's name
	// and what the agent says the call is for.
	Inputs string `toml:"inputs"`
	// Footer is whether a finished reply says how long the run took and
	// what it used: "on" or "off".
	Footer string `toml:"footer"`
	// Streaming is whether Lark types an answer out as it is written: "on"
	// or "off".
	Streaming string `toml:"streaming"`
	// Stop is whether a running reply has a button that stops the run:
	// "button" or "off". The /stop command does so either way.
	Stop string `toml:"stop"`
}

// Map returns the value of each of chat.Settings, by name.
func (s Settings) Map() map[string]string {
	return map[string]string{"respond": s.Respond, "bots": s.Bots, "steps": s.Steps, "notes": s.Notes, "inputs": s.Inputs, "footer": s.Footer, "streaming": s.Streaming, "stop": s.Stop}
}

// Session sets how long agent processes are kept. A zero
// value turns that limit off.
type Session struct {
	// Idle is how long an agent process stays warm after its last turn. The
	// next message after that resumes the session in a new process.
	Idle time.Duration `toml:"idle"`
	// MaxWarm is the most idle agent processes kept; the longest idle is
	// closed first.
	MaxWarm int `toml:"max_warm"`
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
		Chat: Chat{Priority: "next", Ack: "Typing", Done: "DONE", UpdateInterval: 300 * time.Millisecond,
			Settings: Settings{Respond: "mention", Bots: "ignore", Steps: "collapsed", Notes: "answer", Inputs: "off", Footer: "off", Streaming: "on", Stop: "button"}},
		Session: Session{Idle: 30 * time.Minute, MaxWarm: 8},
		Run:     Run{Drain: 5 * time.Minute},
		State:   "~/.local/state/tether",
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
	for _, p := range []*string{&c.Lark.AppSecretFile, &c.Lark.Icons.Done, &c.Lark.Icons.Running, &c.Lark.Icons.Failed, &c.Agent.Dir, &c.State} {
		if *p, err = expand(*p); err != nil {
			return c, err
		}
	}
	for i := range c.Agent.Private {
		if c.Agent.Private[i], err = expand(c.Agent.Private[i]); err != nil {
			return c, err
		}
		if p := c.Agent.Private[i]; !filepath.IsAbs(p) {
			return c, fmt.Errorf("%s: agent.private: %q is not an absolute path", path, p)
		}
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

// check validates what a chat's settings may be.
func (c Config) check() error {
	for key, allowed := range chat.Settings {
		if v := c.Chat.Settings.Map()[key]; !slices.Contains(allowed, v) {
			return fmt.Errorf("chat.%s is %q; it must be one of: %s", key, v, strings.Join(allowed, ", "))
		}
	}
	for id, own := range c.Chats {
		for key, allowed := range chat.Settings {
			// An empty setting follows [chat].
			if v := own.Settings.Map()[key]; v != "" && !slices.Contains(allowed, v) {
				return fmt.Errorf("chats.%s.%s is %q; it must be one of: %s", id, key, v, strings.Join(allowed, ", "))
			}
		}
	}
	return nil
}

// Secret reads the app secret from its file, refusing one other users can
// read.
func (l Lark) Secret() (string, error) {
	path := l.AppSecretFile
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
