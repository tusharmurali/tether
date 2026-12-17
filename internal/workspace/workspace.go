// Package workspace hands each conversation a git worktree of its own that
// is ready to work in. Worktrees are made and prepared ahead of time, so
// taking one needs no install step, and are removed once their conversation
// has gone quiet.
package workspace

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tusharmurali/tether/internal/store"
)

// Repo is a git repository that conversations may get worktrees of.
type Repo struct {
	Name    string
	Path    string
	Base    string // what a worktree starts at, such as "origin/HEAD"
	Prepare string // a shell command run in each new worktree, such as an install
	Spare   int    // how many prepared worktrees to keep ready
}

// Options are a pool's settings.
type Options struct {
	Dir     string // where worktrees are made
	Repos   []Repo
	Keep    time.Duration // a worktree is removed once its conversation is quiet this long; zero for never
	MinFree uint64        // no spare is made while Dir's disk has fewer free bytes; zero for no limit
}

// Pool keeps the worktrees.
type Pool struct {
	opts  Options
	store *store.Store
	log   *slog.Logger

	git    sync.Mutex    // git changes a repository's list of worktrees one at a time
	making sync.Mutex    // one worktree is made on demand at a time
	taken  chan struct{} // told when a spare is taken
}

// New returns a pool. Call Run to keep its spares ready.
func New(opts Options, st *store.Store, log *slog.Logger) *Pool {
	return &Pool{opts: opts, store: st, log: log, taken: make(chan struct{}, 1)}
}

// Run keeps spares ready and removes worktrees no longer in use, until ctx ends.
func (p *Pool) Run(ctx context.Context) {
	// Whatever was still being prepared when the last Run ended is unusable.
	half, err := p.store.UnreadyWorktrees()
	if err != nil {
		p.log.Error("load worktrees", "err", err)
	}
	for _, w := range half {
		p.discard(w, true)
	}
	for {
		p.tidy(ctx)
		select {
		case <-ctx.Done():
			return
		case <-p.taken:
		case <-time.After(time.Hour):
		}
	}
}

func (p *Pool) tidy(ctx context.Context) {
	if p.opts.Keep > 0 {
		stale, err := p.store.StaleWorktrees(time.Now().Add(-p.opts.Keep))
		if err != nil {
			p.log.Error("load worktrees", "err", err)
		}
		for _, w := range stale {
			p.discard(w, false)
		}
	}
	for _, r := range p.opts.Repos {
		for ctx.Err() == nil {
			n, err := p.store.SpareWorktrees(r.Name)
			if err != nil || n >= r.Spare {
				break
			}
			if free, err := free(p.opts.Dir); err == nil && free < p.opts.MinFree {
				p.log.Warn("disk too full for a spare worktree", "repo", r.Name, "free_bytes", free)
				break
			}
			if _, err := p.create(ctx, r, ""); err != nil {
				p.log.Error("prepare spare worktree", "repo", r.Name, "err", err)
				break
			}
		}
	}
}

// Lease returns the path of the conversation's worktree of a repository. The
// first call for a conversation takes a prepared one, or makes one if none is
// ready, and brings it to the newest base; later calls return the same one.
func (p *Pool) Lease(ctx context.Context, scope, repo string) (string, error) {
	var r Repo
	var names []string
	for _, known := range p.opts.Repos {
		names = append(names, known.Name)
		if known.Name == repo {
			r = known
		}
	}
	if r.Name == "" {
		return "", fmt.Errorf("there is no repository named %q; there are: %s", repo, strings.Join(names, ", "))
	}
	path, fresh, err := p.store.LeaseWorktree(scope, repo)
	if err != nil {
		return "", err
	}
	if path == "" {
		// No spare is ready. Another call for this conversation may be
		// making its worktree right now, so look again once it is our turn.
		p.making.Lock()
		defer p.making.Unlock()
		if path, fresh, err = p.store.LeaseWorktree(scope, repo); err != nil {
			return "", err
		}
		if path == "" {
			return p.create(ctx, r, scope) // made at the newest base
		}
	}
	if !fresh {
		return path, nil
	}
	select {
	case p.taken <- struct{}{}:
	default:
	}
	// It was prepared a while ago.
	if _, err := run(ctx, path, "git", "fetch", "--quiet"); err != nil {
		return path + "\n(It could not be brought up to date: " + err.Error() + ")", nil
	}
	if _, err := run(ctx, path, "git", "checkout", "--quiet", "--detach", r.Base); err != nil {
		return path + "\n(It could not be brought up to date: " + err.Error() + ")", nil
	}
	return path, nil
}

// create makes a worktree and prepares it, for a conversation or, with no
// scope, as a spare.
func (p *Pool) create(ctx context.Context, r Repo, scope string) (string, error) {
	var id [4]byte
	rand.Read(id[:])
	path := filepath.Join(p.opts.Dir, r.Name, fmt.Sprintf("%x", id))
	w := store.Worktree{Path: path, Repo: r.Name, Scope: scope}
	if err := p.store.AddWorktree(w); err != nil {
		return "", err
	}
	p.git.Lock()
	_, err := run(ctx, r.Path, "git", "worktree", "add", "--quiet", "--detach", path, r.Base)
	p.git.Unlock()
	if err == nil && r.Prepare != "" {
		_, err = run(ctx, path, "sh", "-c", r.Prepare)
	}
	if err == nil {
		err = p.store.ReadyWorktree(path)
	}
	if err != nil {
		p.discard(w, true)
		return "", err
	}
	return path, nil
}

// discard removes a worktree. Unless forced, one holding changes that are not
// committed is left alone: git refuses to remove it.
func (p *Pool) discard(w store.Worktree, force bool) {
	var repo string
	for _, r := range p.opts.Repos {
		if r.Name == w.Repo {
			repo = r.Path
		}
	}
	if repo == "" {
		p.log.Warn("worktree of a repository no longer set up; left alone", "path", w.Path)
		return
	}
	args := []string{"worktree", "remove", w.Path}
	if force {
		args = append(args, "--force")
	}
	p.git.Lock()
	// Cleanup outlives the context that may have just ended.
	_, err := run(context.Background(), repo, "git", args...)
	if _, gone := os.Stat(w.Path); errors.Is(gone, os.ErrNotExist) {
		_, err = run(context.Background(), repo, "git", "worktree", "prune")
	}
	p.git.Unlock()
	if err != nil {
		p.log.Warn("worktree kept", "path", w.Path, "err", err)
		return
	}
	if err := p.store.DeleteWorktree(w.Path); err != nil {
		p.log.Error("forget worktree", "path", w.Path, "err", err)
	}
}

// run runs a command in dir. Its error carries what the command printed.
func run(ctx context.Context, dir, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return text, fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, text)
	}
	return text, nil
}

// free returns the free bytes on the disk holding dir.
func free(dir string) (uint64, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, err
	}
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}
