package workspace

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tusharmurali/tether/internal/store"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// fixture is a repository cloned from an upstream, and a pool over it whose
// prepare step leaves a file that git ignores, as an install does.
func fixture(t *testing.T, spare int) (p *Pool, upstream string) {
	t.Helper()
	dir := t.TempDir()
	upstream = filepath.Join(dir, "upstream")
	os.Mkdir(upstream, 0o700)
	git(t, upstream, "init", "--quiet", "--initial-branch=main")
	os.WriteFile(filepath.Join(upstream, ".gitignore"), []byte("deps\n"), 0o600)
	git(t, upstream, "add", ".")
	git(t, upstream, "commit", "--quiet", "-m", "first")
	git(t, dir, "clone", "--quiet", upstream, "repo")

	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return New(Options{
		Dir:   filepath.Join(dir, "worktrees"),
		Repos: []Repo{{Name: "app", Path: filepath.Join(dir, "repo"), Base: "origin/HEAD", Prepare: "echo installed > deps", Spare: spare}},
	}, st, slog.New(slog.NewTextHandler(io.Discard, nil))), upstream
}

func TestLeaseTakesAPreparedWorktree(t *testing.T) {
	p, upstream := fixture(t, 1)
	ctx := context.Background()
	p.tidy(ctx)
	if n, _ := p.store.SpareWorktrees("app"); n != 1 {
		t.Fatalf("%d spares after tidying, want 1", n)
	}
	// The upstream moves on after the spare was prepared.
	os.WriteFile(filepath.Join(upstream, "new"), nil, 0o600)
	git(t, upstream, "add", ".")
	git(t, upstream, "commit", "--quiet", "-m", "second")

	path, err := p.Lease(ctx, "chat", "app")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(path, "deps")); string(b) != "installed\n" {
		t.Errorf("the worktree was not prepared: deps = %q", b)
	}
	if _, err := os.Stat(filepath.Join(path, "new")); err != nil {
		t.Errorf("the worktree is not at the newest base: %v", err)
	}
	if n, _ := p.store.SpareWorktrees("app"); n != 0 {
		t.Errorf("%d spares after a lease, want 0", n)
	}

	// The conversation keeps its worktree, with its work.
	git(t, path, "switch", "--quiet", "-c", "work")
	if again, err := p.Lease(ctx, "chat", "app"); err != nil || again != path {
		t.Errorf("second lease = %q, %v; want %q", again, err, path)
	}
	if branch := git(t, path, "branch", "--show-current"); branch != "work" {
		t.Errorf("the second lease moved the worktree to %q", branch)
	}
	// Another conversation gets another, made on the spot.
	other, err := p.Lease(ctx, "chat2", "app")
	if err != nil || other == path {
		t.Errorf("another conversation's lease = %q, %v", other, err)
	}
	if _, err := p.Lease(ctx, "chat", "nope"); err == nil || !strings.Contains(err.Error(), "app") {
		t.Errorf("unknown repository: %v", err)
	}
}

func TestQuietWorktreesAreRemovedUnlessTheyHoldWork(t *testing.T) {
	p, _ := fixture(t, 0)
	ctx := context.Background()
	clean, err := p.Lease(ctx, "clean", "app")
	if err != nil {
		t.Fatal(err)
	}
	dirty, err := p.Lease(ctx, "dirty", "app")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dirty, "unsaved"), nil, 0o600)

	p.opts.Keep = time.Hour
	p.tidy(ctx)
	if _, err := os.Stat(clean); err != nil {
		t.Fatalf("a worktree in use was removed: %v", err)
	}
	p.opts.Keep = time.Nanosecond
	time.Sleep(2 * time.Millisecond)
	p.tidy(ctx)
	if _, err := os.Stat(clean); err == nil {
		t.Error("a quiet, clean worktree was kept")
	}
	if _, err := os.Stat(filepath.Join(dirty, "unsaved")); err != nil {
		t.Errorf("a worktree with uncommitted work was removed: %v", err)
	}
	if list := git(t, p.opts.Repos[0].Path, "worktree", "list"); strings.Contains(list, clean) || !strings.Contains(list, filepath.Base(dirty)) {
		t.Errorf("git's list of worktrees:\n%s", list)
	}
}

func TestFailedPrepareLeavesNothing(t *testing.T) {
	p, _ := fixture(t, 0)
	p.opts.Repos[0].Prepare = "echo broken install; exit 3"
	if _, err := p.Lease(context.Background(), "chat", "app"); err == nil || !strings.Contains(err.Error(), "broken install") {
		t.Fatalf("lease with a failing prepare: %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(p.opts.Dir, "app")); len(entries) != 0 {
		t.Errorf("%d worktrees left behind", len(entries))
	}
	if n, _ := p.store.SpareWorktrees("app"); n != 0 {
		t.Errorf("%d worktrees still recorded", n)
	}
}

func TestNoSpareOnAFullDisk(t *testing.T) {
	p, _ := fixture(t, 1)
	p.opts.MinFree = 1 << 62
	p.tidy(context.Background())
	if n, _ := p.store.SpareWorktrees("app"); n != 0 {
		t.Errorf("%d spares made with too little free disk", n)
	}
}

func TestRunClearsHalfPreparedWorktrees(t *testing.T) {
	p, _ := fixture(t, 0)
	path := filepath.Join(p.opts.Dir, "app", "half")
	git(t, p.opts.Repos[0].Path, "worktree", "add", "--quiet", "--detach", path, "origin/HEAD")
	p.store.AddWorktree(store.Worktree{Path: path, Repo: "app"})
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, err := os.Stat(path); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the half-prepared worktree was never removed")
		}
	}
	stop()
	<-done
}

func TestOneConversationGetsOneWorktree(t *testing.T) {
	p, _ := fixture(t, 0)
	paths := make([]string, 4)
	var wg sync.WaitGroup
	for i := range paths {
		wg.Go(func() {
			var err error
			if paths[i], err = p.Lease(context.Background(), "chat", "app"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for _, path := range paths {
		if path != paths[0] {
			t.Fatalf("leases at once gave different worktrees: %v", paths)
		}
	}
}
