package config

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoad(t *testing.T) {
	home, _ := os.UserHomeDir()
	c, err := Load(write(t, "[lark]\napp_id = \"cli_x\"\napp_secret_file = \"~/secret\"\n\n[chat]\nupdate_interval = \"1s\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Lark.AppSecretFile != filepath.Join(home, "secret") || c.Agent.Dir != home {
		t.Errorf("paths not expanded: %+v", c)
	}
	if c.Agent.Command != "claude" || c.Chat.Priority != "next" || time.Duration(c.Chat.UpdateInterval) != time.Second {
		t.Errorf("defaults and overrides: %+v", c)
	}

	if time.Duration(c.Session.Idle) != 30*time.Minute || c.Session.MaxWarm != 8 || c.Session.Rotate != 0 ||
		c.Run.Timeout != 0 || c.Run.IdleTimeout != 0 || time.Duration(c.Run.Drain) != 5*time.Minute {
		t.Errorf("lifecycle defaults: %+v %+v", c.Session, c.Run)
	}
	c, err = Load(write(t, "[lark]\napp_id = \"a\"\napp_secret_file = \"s\"\n[session]\nidle = \"0\"\nrotate = \"12h\"\n[run]\nidle_timeout = \"45m\"\n"))
	if err != nil || c.Session.Idle != 0 || time.Duration(c.Session.Rotate) != 12*time.Hour || time.Duration(c.Run.IdleTimeout) != 45*time.Minute {
		t.Errorf("lifecycle overrides: %+v %+v, %v", c.Session, c.Run, err)
	}

	if c.Location() != time.Local {
		t.Errorf("default zone = %v", c.Location())
	}
	c, err = Load(write(t, "timezone = \"Australia/Sydney\"\n[lark]\napp_id = \"a\"\napp_secret_file = \"s\"\n"))
	if err != nil || c.Location().String() != "Australia/Sydney" {
		t.Errorf("zone = %v, %v", c.Location(), err)
	}

	for body, want := range map[string]string{
		"[lark]\napp_secret_file = \"s\"\n":                                           "lark.app_id is not set",
		"timezone = \"Mars/Base\"\n[lark]\napp_id = \"a\"\napp_secret_file = \"s\"\n": "timezone",
		"[lark]\napp_id = \"a\"\n":                                                    "lark.app_secret_file is not set",
		"[lark]\napp_id = \"a\"\napp_secret_file = \"s\"\ntypo = 1\n":                 `unknown setting "lark.typo"`,
		"[lark]\napp_id = \"a\"\napp_secret_file = \"s\"\n[chat]\npriority=\"x\"\n":   "must be next, now or later",
	} {
		if _, err := Load(write(t, body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Load(%q) error = %v, want it to mention %q", body, err, want)
		}
	}
}

func TestAccessAndPrivatePaths(t *testing.T) {
	home, _ := os.UserHomeDir()
	const lark = "[lark]\napp_id = \"a\"\napp_secret_file = \"s\"\n"
	c, err := Load(write(t, lark+"[agent]\nprivate = [\"~/.config/tool\", \"/etc/tool\"]\n[access]\ntalk = [\"ou_1\"]\noperate = [\"ou_2\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Agent.Private; len(got) != 2 || got[0] != filepath.Join(home, ".config/tool") || got[1] != "/etc/tool" {
		t.Errorf("private = %q", got)
	}
	if len(c.Access.Talk) != 1 || c.Access.Talk[0] != "ou_1" || len(c.Access.Operate) != 1 || c.Access.Operate[0] != "ou_2" {
		t.Errorf("access = %+v", c.Access)
	}
	if _, err := Load(write(t, lark+"[agent]\nprivate = [\"tool\"]\n")); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Errorf("a relative private path: %v", err)
	}
}

func TestRepos(t *testing.T) {
	home, _ := os.UserHomeDir()
	const lark = "[lark]\napp_id = \"a\"\napp_secret_file = \"s\"\n"
	c, err := Load(write(t, "state = \"/var/tether\"\n"+lark+"[repo.app]\npath = \"~/code/app\"\nprepare = \"make deps\"\nspare = 2\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := Repo{Path: filepath.Join(home, "code/app"), Base: "origin/HEAD", Prepare: "make deps", Spare: 2}
	if c.Repo["app"] != want {
		t.Errorf("repo = %+v", c.Repo["app"])
	}
	if c.Worktrees.Dir != "/var/tether/worktrees" || time.Duration(c.Worktrees.Keep) != 72*time.Hour {
		t.Errorf("worktrees = %+v", c.Worktrees)
	}
	for body, want := range map[string]string{
		"[repo.app]\nprepare = \"x\"\n":           "path",
		"[repo.App]\npath = \"/r\"\n":             "lower-case",
		"[repo.app]\npath = \"/r\"\nspare = -1\n": "negative",
	} {
		if _, err := Load(write(t, lark+body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", body, err)
		}
	}
}

func TestDisplayAndHooks(t *testing.T) {
	const lark = "[lark]\napp_id = \"a\"\napp_secret_file = \"s\"\n"
	c, err := Load(write(t, lark+"[chat]\nsteps = \"off\"\n[chats.oc_1]\nreasoning = \"open\"\nstyle = \"agent\"\n[hook]\nrun_end = \"logger done\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	own := c.Chats["oc_1"].Settings.Map()
	if c.Chat.Steps != "off" || own["reasoning"] != "open" || own["style"] != "agent" || own["steps"] != "" || c.Hook["run_end"] != "logger done" {
		t.Errorf("chat = %+v, chats = %+v, hook = %v", c.Chat, c.Chats, c.Hook)
	}
	c, err = Load(write(t, lark))
	want := map[string]string{"respond": "mention", "bots": "ignore", "style": "card", "steps": "open", "reasoning": "off", "footer": "off", "streaming": "off"}
	if err != nil || !maps.Equal(c.Chat.Settings.Map(), want) {
		t.Errorf("default settings = %v, %v", c.Chat.Settings.Map(), err)
	}
	for body, want := range map[string]string{
		"[chat]\nsteps = \"loud\"\n":       "chat.steps",
		"[chats.oc_1]\nsteps = \"loud\"\n": "chats.oc_1.steps",
		"[hook]\nrun_stop = \"x\"\n":       "no such event",
	} {
		if _, err := Load(write(t, lark+body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", body, err)
		}
	}
}

func TestSecret(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(path, []byte("s3cret\n"), 0o644)
	if _, err := (Lark{AppSecretFile: path}).Secret(); err == nil {
		t.Error("a world-readable secret file was accepted")
	}
	os.Chmod(path, 0o600)
	if got, err := (Lark{AppSecretFile: path}).Secret(); err != nil || got != "s3cret" {
		t.Errorf("Secret = %q, %v", got, err)
	}
}

func TestTriggers(t *testing.T) {
	const lark = "[lark]\napp_id = \"a\"\napp_secret_file = \"s\"\n"
	c, err := Load(write(t, lark+`
[chat]
send_to = ["ops"]

[chats.oc_1]
name = "ops"
respond = "always"

[http]
listen = "127.0.0.1:8787"

[webhook.alerts]
chat = "ops"
secret_file = "~/alerts.secret"
prompt = "An alert arrived."
fresh = true

[job.ci-watch]
chat = "ops"
schedule = "every 5m"
prompt = "CI is red."
gate = "exit 1"
`))
	if err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	if c.Chat.Respond != "mention" || c.Chat.Bots != "ignore" || c.Chats["oc_1"].Respond != "always" {
		t.Errorf("policy: %+v %+v", c.Chat, c.Chats)
	}
	if c.ChatID("ops") != "oc_1" || c.ChatID("oc_9") != "oc_9" {
		t.Errorf("ChatID: %q %q", c.ChatID("ops"), c.ChatID("oc_9"))
	}
	if h := c.Webhook["alerts"]; h.SecretFile != filepath.Join(home, "alerts.secret") || !h.Fresh {
		t.Errorf("webhook: %+v", h)
	}
	if j := c.Job["ci-watch"]; j.Gate != "exit 1" || j.Schedule != "every 5m" {
		t.Errorf("job: %+v", j)
	}

	for body, want := range map[string]string{
		"[chat]\nrespond = \"sometimes\"\n":                                `chat.respond is "sometimes"`,
		"[chats.oc_1]\nbots = \"all\"\n":                                   `chats.oc_1.bots is "all"`,
		"[chats.oc_1]\nname = \"a\"\n[chats.oc_2]\nname = \"a\"\n":         `two chats are named "a"`,
		"[webhook.x]\nchat = \"c\"\nsecret_file = \"s\"\nprompt = \"p\"\n": "needs http.listen",
		"[http]\nlisten = \":1\"\n[webhook.x]\nchat = \"c\"\n":             "needs chat, secret_file and prompt",
		"[http]\nlisten = \":1\"\n[webhook.\"a b\"]\nchat = \"c\"\n":       "may hold only",
		"[job.x]\nchat = \"c\"\nprompt = \"p\"\nschedule = \"in 5m\"\n":    "must start with every or cron",
		"[job.x]\nchat = \"c\"\nprompt = \"p\"\nschedule = \"every 5s\"\n": "a minute or more",
		"[job.x]\nschedule = \"every 5m\"\n":                               "needs chat, schedule and prompt",
	} {
		if _, err := Load(write(t, lark+body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Load(%q) error = %v, want it to mention %q", body, err, want)
		}
	}
}

func TestWebhookSecret(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(path, []byte("\n"), 0o600)
	if _, err := (Webhook{SecretFile: path}).Secret(); err == nil {
		t.Error("an empty secret file was accepted")
	}
}
