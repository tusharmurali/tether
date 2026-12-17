// Command tether bridges a chat platform to a coding agent.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tusharmurali/tether/internal/agent"
	"github.com/tusharmurali/tether/internal/agent/claude"
	"github.com/tusharmurali/tether/internal/chat/lark"
	"github.com/tusharmurali/tether/internal/config"
	"github.com/tusharmurali/tether/internal/session"
	"github.com/tusharmurali/tether/internal/store"
	"github.com/tusharmurali/tether/internal/tools"
	"github.com/tusharmurali/tether/internal/trigger"
	"github.com/tusharmurali/tether/internal/workspace"
)

const usage = `usage:
  tether run [--config file]      run the bridge
  tether doctor [--config file]   check that the bridge can run

The config file is ~/.config/tether/config.toml unless --config names
another. A running bridge rereads it on a hangup signal (systemctl reload).`

func main() {
	var err error
	switch args := os.Args[1:]; {
	case len(args) > 0 && args[0] == "run":
		err = run(args[1:])
	case len(args) > 0 && args[0] == "doctor":
		err = doctor(args[1:])
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "tether:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	path, err := configPath("tether run", args)
	if err != nil {
		return err
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	secret, err := cfg.Lark.Secret()
	if err != nil {
		return err
	}
	if len(cfg.Agent.Private) > 0 {
		if _, err := exec.LookPath("bwrap"); err != nil {
			return errors.New("agent.private needs bubblewrap (the bwrap command), which runs on Linux only")
		}
	}
	hooks, err := webhooks(cfg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.State, 0o700); err != nil {
		return err
	}
	unlock, err := lock(cfg.State)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := store.Open(filepath.Join(cfg.State, "tether.db"))
	if err != nil {
		return err
	}
	defer st.Close()

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	bot, err := lark.New(ctx, lark.Options{AppID: cfg.Lark.AppID, AppSecret: secret, Domain: cfg.Lark.Domain}, log)
	if err != nil {
		return err
	}
	// Agents reach the bridge's tools on a port of this machine only.
	toolsListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	toolsURL := "http://" + toolsListener.Addr().String()

	var lease func(ctx context.Context, scope, repo string) (string, error)
	if len(cfg.Repo) > 0 {
		var repos []workspace.Repo
		for name, r := range cfg.Repo {
			repos = append(repos, workspace.Repo{Name: name, Path: r.Path, Base: r.Base, Prepare: r.Prepare, Spare: r.Spare})
		}
		pool := workspace.New(workspace.Options{Dir: cfg.Worktrees.Dir, Repos: repos, Keep: cfg.Worktrees.Keep,
			MinFree: uint64(cfg.Worktrees.MinFreeGB) << 30}, st, log)
		lease = pool.Lease
		go pool.Run(ctx)
	}
	m := session.NewManager(bot,
		&claude.Agent{Command: cfg.Agent.Command, Args: cfg.Agent.Args, Stderr: os.Stderr},
		st, sessionConfig(cfg, toolsURL, lease), log)

	serve := func(srv *http.Server, listen func() error) {
		srv.ReadHeaderTimeout = 10 * time.Second
		go func() {
			if err := listen(); !errors.Is(err, http.ErrServerClosed) {
				log.Error("http listener", "addr", srv.Addr, "err", err)
			}
		}()
		go func() {
			<-ctx.Done()
			srv.Close()
		}()
	}
	toolsServer := &http.Server{Handler: tools.Handler(m)}
	serve(toolsServer, func() error { return toolsServer.Serve(toolsListener) })
	var webhook atomic.Pointer[http.Handler] // replaced when the config file is reloaded
	handle := trigger.Handler(hooks, m)
	webhook.Store(&handle)
	if cfg.HTTP.Listen != "" {
		srv := &http.Server{Addr: cfg.HTTP.Listen, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (*webhook.Load()).ServeHTTP(w, r) })}
		serve(srv, srv.ListenAndServe)
	}

	// A hangup signal rereads the config file. What is set up once at the
	// start stays as it was: [lark], [http], [repo], [worktrees], state and
	// the agent's command.
	hangups := make(chan os.Signal, 1)
	signal.Notify(hangups, syscall.SIGHUP)
	go func() {
		for range hangups {
			next, err := config.Load(path)
			var hooks []trigger.Webhook
			if err == nil {
				hooks, err = webhooks(next)
			}
			if err != nil {
				log.Error("the config file was not reloaded", "err", err)
				continue
			}
			m.Reload(sessionConfig(next, toolsURL, lease))
			handle := trigger.Handler(hooks, m)
			webhook.Store(&handle)
			log.Info("the config file was reloaded")
		}
	}()
	// The first signal to stop lets running turns finish; a second, or
	// run.drain passing, stops them.
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-signals
		log.Info("stopping once running turns finish; signal again to stop now")
		m.Drain()
		select {
		case <-signals:
		case <-time.After(cfg.Run.Drain):
		}
		stop()
	}()
	log.Info("tether is running", "app", cfg.Lark.AppID)
	return m.Run(ctx)
}

// configPath reads a command's --config flag.
func configPath(command string, args []string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	flags := flag.NewFlagSet(command, flag.ExitOnError)
	path := flags.String("config", filepath.Join(home, ".config", "tether", "config.toml"), "path to the config file")
	flags.Parse(args)
	return *path, nil
}

// lock makes this process the only bridge using a state directory.
func lock(state string) (unlock func(), err error) {
	f, err := os.OpenFile(filepath.Join(state, "tether.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another bridge is running on %s", state)
	}
	return func() { f.Close() }, nil
}

func webhooks(cfg config.Config) ([]trigger.Webhook, error) {
	var hooks []trigger.Webhook
	for name, h := range cfg.Webhook {
		secret, err := h.Secret()
		if err != nil {
			return nil, err
		}
		hooks = append(hooks, trigger.Webhook{Name: name, Chat: cfg.ChatID(h.Chat), Secret: []byte(secret),
			Prompt: h.Prompt, Fresh: h.Fresh})
	}
	return hooks, nil
}

// sessionConfig is the part of the settings that conversations follow. lease
// hands out worktrees; it is nil where no repository is set up.
func sessionConfig(cfg config.Config, toolsURL string, lease func(ctx context.Context, scope, repo string) (string, error)) session.Config {
	sc := session.Config{
		Dir:            cfg.Agent.Dir,
		Priority:       agent.Priority(cfg.Chat.Priority),
		Ack:            cfg.Chat.Ack,
		UpdateInterval: cfg.Chat.UpdateInterval,
		Idle:           cfg.Session.Idle,
		MaxWarm:        cfg.Session.MaxWarm,
		Rotate:         cfg.Session.Rotate,
		RunTimeout:     cfg.Run.Timeout,
		RunIdleTimeout: cfg.Run.IdleTimeout,
		Location:       cfg.Location(),
		ToolsURL:       toolsURL,
		MediaDir:       filepath.Join(cfg.State, "media"),
		Dirs:           []string{filepath.Join(cfg.State, "media")},
		Prompt:         "You are reached through tether, a chat bridge: what you answer is posted in a chat.",
		Settings:       cfg.Chat.Settings.Map(),
		Chats:          map[string]session.Chat{},
		Hooks:          cfg.Hook,
		Talk:           cfg.Access.Talk,
		Operate:        cfg.Access.Operate,
		Private:        cfg.Agent.Private,
		PrivateDir:     filepath.Join(cfg.State, "private"),
	}
	for id, c := range cfg.Chats {
		sc.Chats[id] = session.Chat{Name: c.Name, Settings: c.Settings.Map()}
	}
	for _, ref := range cfg.Chat.SendTo {
		sc.SendTo = append(sc.SendTo, cfg.ChatID(ref))
	}
	for name, j := range cfg.Job {
		sc.Jobs = append(sc.Jobs, session.Job{Name: name, Chat: cfg.ChatID(j.Chat), Schedule: j.Schedule,
			Prompt: j.Prompt, Fresh: j.Fresh, Gate: j.Gate})
	}
	if lease != nil {
		sc.Lease = lease
		sc.Repos = slices.Sorted(maps.Keys(cfg.Repo))
		sc.Dirs = append(sc.Dirs, cfg.Worktrees.Dir)
	}
	return sc
}
