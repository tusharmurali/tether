package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCommand(t *testing.T) {
	dir := t.TempDir()
	root, folder, file := filepath.Join(dir, "private"), filepath.Join(dir, "home", ".tool"), filepath.Join(dir, "home", ".netrc")
	os.MkdirAll(filepath.Dir(file), 0o700)
	os.WriteFile(file, []byte("the owner's"), 0o600)

	argv, err := Command(root, "ou_1", []string{folder, file})
	if err != nil {
		t.Fatal(err)
	}
	ownFolder := filepath.Join(root, "ou_1", "%2F"+strings.ReplaceAll(folder[1:], "/", "%2F"))
	ownFile := filepath.Join(root, "ou_1", "%2F"+strings.ReplaceAll(file[1:], "/", "%2F"))
	want := []string{"bwrap", "--dev-bind", "/", "/", "--tmpfs", root,
		"--bind", ownFolder, folder, "--bind", ownFile, file, "--die-with-parent", "--"}
	if !slices.Equal(argv, want) {
		t.Fatalf("got  %q\nwant %q", argv, want)
	}
	if info, err := os.Stat(ownFolder); err != nil || !info.IsDir() {
		t.Errorf("the copy of a missing path should be a directory: %v", err)
	}
	if b, err := os.ReadFile(ownFile); err != nil || len(b) != 0 {
		t.Errorf("the copy of a file should be an empty file: %q, %v", b, err)
	}

	// A copy that has content keeps it.
	os.WriteFile(ownFile, []byte("mine"), 0o600)
	if _, err := Command(root, "ou_1", []string{file}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(ownFile); string(b) != "mine" {
		t.Errorf("the copy was overwritten: %q", b)
	}

	for _, user := range []string{"", ".", ".."} {
		if _, err := Command(root, user, nil); err == nil {
			t.Errorf("user %q was accepted", user)
		}
	}
	if argv, _ := Command(root, "a/../b", nil); len(argv) == 0 {
		t.Error("a user ID with a slash should be usable")
	} else if _, err := os.Stat(filepath.Join(root, "b")); err == nil {
		t.Error("a user ID with a slash escaped its directory")
	}
}

// TestUsersAreKeptApart runs the real thing where bubblewrap is installed.
func TestUsersAreKeptApart(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("bubblewrap is not installed")
	}
	dir := t.TempDir()
	root, path := filepath.Join(dir, "private"), filepath.Join(dir, "home", ".tool")
	run := func(user, script string) string {
		argv, err := Command(root, user, []string{path})
		if err != nil {
			t.Fatal(err)
		}
		out, _ := exec.Command(argv[0], append(argv[1:], "sh", "-c", script)...).CombinedOutput()
		return strings.TrimSpace(string(out))
	}
	run("ou_1", "echo one > "+path+"/secret")
	run("ou_2", "echo two > "+path+"/secret")
	if got := run("ou_1", "cat "+path+"/secret"); got != "one" {
		t.Errorf("the first user reads %q at the path; want their own", got)
	}
	if got := run("ou_1", "ls "+root); got != "" {
		t.Errorf("the first user sees %q under the copies' directory", got)
	}
}
