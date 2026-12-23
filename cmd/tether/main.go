// Command tether bridges a chat platform to a coding agent.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/tusharmurali/tether/internal/agent"
	"github.com/tusharmurali/tether/internal/agent/claude"
	"github.com/tusharmurali/tether/internal/chat/lark"
	"github.com/tusharmurali/tether/internal/config"
	"github.com/tusharmurali/tether/internal/session"
	"github.com/tusharmurali/tether/internal/store"
	"github.com/tusharmurali/tether/internal/tools"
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
	bot, err := lark.New(ctx, lark.Options{AppID: cfg.Lark.AppID, AppSecret: secret, Domain: cfg.Lark.Domain, Icons: lark.Icons(cfg.Lark.Icons)}, log)
	if err != nil {
		return err
	}
	// Agents reach the bridge's tools on a port of this machine only.
	toolsListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	toolsURL := "http://" + toolsListener.Addr().String()

	m := session.NewManager(bot,
		&claude.Agent{Command: cfg.Agent.Command, Args: cfg.Agent.Args, Stderr: os.Stderr},
		st, sessionConfig(cfg, toolsURL), log)

	toolsServer := &http.Server{Handler: tools.Handler(m), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := toolsServer.Serve(toolsListener); !errors.Is(err, http.ErrServerClosed) {
			log.Error("tools listener", "err", err)
		}
	}()

	// A hangup signal rereads the config file. What is set up once at the
	// start stays as it was: [lark], state and the agent's command.
	hangups := make(chan os.Signal, 1)
	signal.Notify(hangups, syscall.SIGHUP)
	go func() {
		for range hangups {
			next, err := config.Load(path)
			if err != nil {
				log.Error("the config file was not reloaded", "err", err)
				continue
			}
			m.Reload(sessionConfig(next, toolsURL))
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
	err = m.Run(ctx)
	// Requests being answered get a moment to end.
	ending, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	toolsServer.Shutdown(ending)
	return err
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
	if flags.NArg() > 0 {
		return "", fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	return *path, nil
}

var errRunning = errors.New("another bridge is running")

// lock makes this process the only bridge using a state directory.
func lock(state string) (unlock func(), err error) {
	f, err := os.OpenFile(filepath.Join(state, "tether.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			err = fmt.Errorf("%w on %s", errRunning, state)
		}
		return nil, err
	}
	return func() { f.Close() }, nil
}

// sessionConfig is the part of the settings that conversations follow.
func sessionConfig(cfg config.Config, toolsURL string) session.Config {
	sc := session.Config{
		Dir:            cfg.Agent.Dir,
		Priority:       agent.Priority(cfg.Chat.Priority),
		Ack:            cfg.Chat.Ack,
		Done:           cfg.Chat.Done,
		UpdateInterval: cfg.Chat.UpdateInterval,
		Idle:           cfg.Session.Idle,
		MaxWarm:        cfg.Session.MaxWarm,
		RunTimeout:     cfg.Run.Timeout,
		RunIdleTimeout: cfg.Run.IdleTimeout,
		Location:       cfg.Location(),
		ToolsURL:       toolsURL,
		MediaDir:       filepath.Join(cfg.State, "media"),
		Dirs:           []string{filepath.Join(cfg.State, "media")},
		Prompt:         "You are reached through tether, a chat bridge: what you answer is posted in a chat.",
		Settings:       cfg.Chat.Settings.Map(),
		Chats:          map[string]map[string]string{},
		Talk:           cfg.Access.Talk,
		Operate:        cfg.Access.Operate,
		Private:        cfg.Agent.Private,
		PrivateDir:     filepath.Join(cfg.State, "private"),
	}
	for id, c := range cfg.Chats {
		sc.Chats[id] = c.Settings.Map()
	}
	return sc
}
