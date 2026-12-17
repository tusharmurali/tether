package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/tusharmurali/tether/internal/chat/lark"
	"github.com/tusharmurali/tether/internal/config"
)

// doctor checks, one line each, what the bridge needs in order to run.
func doctor(args []string) error {
	path, err := configPath("tether doctor", args)
	if err != nil {
		return err
	}
	failed := false
	check := func(what string, err error) {
		if err != nil {
			failed = true
			fmt.Printf("FAIL  %s: %v\n", what, err)
		} else {
			fmt.Printf("ok    %s\n", what)
		}
	}
	command := func(name string, args ...string) (string, error) {
		out, err := exec.Command(name, args...).CombinedOutput()
		text := strings.TrimSpace(string(out))
		if err != nil && text != "" {
			return "", fmt.Errorf("%v: %s", err, text)
		}
		return text, err
	}

	cfg, err := config.Load(path)
	if check("config file "+path, err); err != nil {
		return errors.New("fix the config file, then run this again")
	}
	secret, err := cfg.Lark.Secret()
	check("app secret file", err)
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_, err = lark.New(ctx, lark.Options{AppID: cfg.Lark.AppID, AppSecret: secret, Domain: cfg.Lark.Domain},
			slog.New(slog.NewTextHandler(io.Discard, nil)))
		cancel()
		check("sign-in to the chat platform as the bot", err)
	}
	version, err := command(cfg.Agent.Command, "--version")
	check(strings.TrimSpace("agent command "+cfg.Agent.Command+" "+version), err)
	_, err = os.ReadDir(cfg.Agent.Dir)
	check("agent working directory "+cfg.Agent.Dir, err)
	err = os.MkdirAll(cfg.State, 0o700)
	if err == nil {
		var f *os.File
		if f, err = os.CreateTemp(cfg.State, "doctor"); err == nil {
			f.Close()
			err = os.Remove(f.Name())
		}
	}
	check("state directory "+cfg.State, err)
	for name, hook := range cfg.Webhook {
		_, err := hook.Secret()
		check("webhook "+name+": secret file", err)
	}
	if len(cfg.Agent.Private) > 0 {
		_, err := exec.LookPath("bwrap")
		check("bubblewrap, for agent.private", err)
	}
	for name, repo := range cfg.Repo {
		_, err := command("git", "-C", repo.Path, "rev-parse", "--verify", "--quiet", repo.Base+"^{commit}")
		check(fmt.Sprintf("repo %s: %s at %s", name, repo.Base, repo.Path), err)
	}
	if unlock, err := lock(cfg.State); err == nil {
		unlock()
		fmt.Println("note  the bridge is not running")
	} else {
		fmt.Println("note  the bridge is running")
	}
	if failed {
		return errors.New("some checks failed")
	}
	return nil
}
