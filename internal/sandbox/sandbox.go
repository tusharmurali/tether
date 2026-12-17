// Package sandbox gives each chat user a copy of their own of chosen paths. A
// command it wraps finds that user's copy at each path and cannot see anyone
// else's. It relies on bubblewrap, so it works on Linux only.
package sandbox

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
)

// Command returns the words to put before a command that is run for user.
// The copies are kept under root, one directory per user, and start empty.
func Command(root, user string, paths []string) ([]string, error) {
	name := url.PathEscape(user)
	if name == "" || name == "." || name == ".." {
		return nil, fmt.Errorf("%q cannot name a user's directory", user)
	}
	// Everything stays as it is, except that root is hidden and each path
	// shows the user's copy.
	argv := []string{"bwrap", "--dev-bind", "/", "/", "--tmpfs", root}
	for _, path := range paths {
		own := filepath.Join(root, name, url.PathEscape(path))
		if err := create(own, path); err != nil {
			return nil, err
		}
		argv = append(argv, "--bind", own, path)
	}
	return append(argv, "--die-with-parent", "--"), nil
}

// create makes an empty copy at own, unless there is one: a file if like is
// a file, and otherwise a directory.
func create(own, like string) error {
	if info, err := os.Stat(like); err != nil || info.IsDir() {
		return os.MkdirAll(own, 0o700)
	}
	if err := os.MkdirAll(filepath.Dir(own), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(own, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}
