package store

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestStore(t *testing.T) {
	// The path is one a URL would read as more than a path.
	path := filepath.Join(t.TempDir(), "a b?c#d%20e.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}

	if id, _, err := s.Session("chat"); err != nil || id != "" {
		t.Fatalf("empty store: %q, %v", id, err)
	}
	for _, id := range []string{"a", "b"} {
		if err := s.SetSession("chat", id); err != nil {
			t.Fatal(err)
		}
	}
	if fresh, err := s.Accept("m1", "chat", []byte("one")); err != nil || !fresh {
		t.Fatalf("first delivery: %v, %v", fresh, err)
	}
	if fresh, err := s.Accept("m1", "chat", []byte("one")); err != nil || fresh {
		t.Fatalf("second delivery: %v, %v", fresh, err)
	}
	for _, id := range []string{"m2", "m3"} {
		if _, err := s.Accept(id, "chat", []byte(id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(s.Finish("m1"), s.Start("m2")); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// State survives a reopen.
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if id, used, _ := s.Session("chat"); id != "b" || time.Since(used) > time.Minute {
		t.Errorf("session after reopen = %q used %v, want b used just now", id, used)
	}
	if fresh, _ := s.Accept("m1", "chat", []byte("one")); fresh {
		t.Error("message accepted twice across a reopen")
	}
	left, err := s.Unfinished()
	if err != nil || len(left) != 2 || string(left[0].Message) != "m2" || !left[0].Started ||
		string(left[1].Message) != "m3" || left[1].Started {
		t.Errorf("unfinished = %+v, %v; want m2 started, then m3 not started", left, err)
	}
	if err := s.ClearSession("chat"); err != nil {
		t.Fatal(err)
	}
	if id, _, _ := s.Session("chat"); id != "" {
		t.Errorf("session after clear = %q", id)
	}
}

func TestJobs(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "tether.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	due := time.UnixMilli(1_800_000_000_000)
	a, err := s.AddJob(Job{Scope: "chat", Origin: []byte("m1"), Schedule: "@every 1h", Prompt: "check", Fresh: true, Next: due})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := s.AddJob(Job{Scope: "other", Origin: []byte("m2"), Schedule: "at x", Prompt: "remind", Next: due})

	jobs, err := s.Jobs("chat")
	want := Job{ID: a, Scope: "chat", Origin: []byte("m1"), Schedule: "@every 1h", Prompt: "check", Fresh: true, Next: due}
	if err != nil || len(jobs) != 1 || !reflect.DeepEqual(jobs[0], want) {
		t.Errorf("Jobs(chat) = %+v, %v; want %+v", jobs, err, want)
	}
	if all, _ := s.Jobs(""); len(all) != 2 {
		t.Errorf("all jobs = %+v", all)
	}

	// A conversation cannot touch another's job.
	if ok, _ := s.DeleteJob("chat", b); ok {
		t.Error("deleted another conversation's job")
	}
	if ok, _ := s.SetJobNext("chat", b, time.Time{}); ok {
		t.Error("paused another conversation's job")
	}
	if ok, err := s.SetJobNext("chat", a, time.Time{}); !ok || err != nil {
		t.Fatalf("pause: %v, %v", ok, err)
	}
	if jobs, _ := s.Jobs("chat"); !jobs[0].Next.IsZero() {
		t.Errorf("paused job is due at %v", jobs[0].Next)
	}
	if ok, _ := s.DeleteJob("chat", a); !ok {
		t.Error("could not delete own job")
	}
	c, _ := s.AddJob(Job{Scope: "chat", Origin: []byte("m3"), Schedule: "at x", Prompt: "p", Next: due})
	if c <= b {
		t.Errorf("job ID %d was reused; last was %d", c, b)
	}
}

func TestOpenBringsTheSchemaUpToDate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tether.db")
	for range 2 { // the second Open finds nothing left to do
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		var version int
		if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != len(migrations) {
			t.Fatalf("schema version = %d, %v; want %d", version, err, len(migrations))
		}
		s.Close()
	}
}

func TestPrune(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "tether.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.Accept("done", "chat", []byte("done"))
	_, err2 := s.Accept("waiting", "chat", []byte("waiting"))
	if err := errors.Join(err, err2, s.Finish("done"), s.SetSession("chat", "id")); err != nil {
		t.Fatal(err)
	}

	if err := s.Prune(time.Now().Add(24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if fresh, _ := s.Accept("done", "chat", []byte("done")); fresh {
		t.Error("a request done a day ago was forgotten; one delivered again would run twice")
	}
	if err := s.Prune(time.Now().Add(31 * 24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if fresh, _ := s.Accept("done", "chat", []byte("done")); !fresh {
		t.Error("a request done a month ago was kept")
	}
	if left, _ := s.Unfinished(); len(left) != 2 || string(left[0].Message) != "waiting" {
		t.Errorf("unfinished = %+v; a request not yet done is never forgotten", left)
	}
	if id, _, _ := s.Session("chat"); id != "" {
		t.Errorf("session %q of a conversation quiet for a month was kept", id)
	}
}
