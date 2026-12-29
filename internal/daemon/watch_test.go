package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/CaliLuke/earwig/internal/config"
	"github.com/CaliLuke/earwig/internal/spool"
)

func TestWatcherTimesOutSweepWithoutClaimingSuccess(t *testing.T) {
	dir := t.TempDir()
	helper := filepath.Join(dir, "hanging-helper")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\nsleep 10\n"), 0700); err != nil {
		t.Fatal(err)
	}
	s, err := spool.Open(filepath.Join(dir, "spool.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.SetHealth("last_sweep_success", "old"); err != nil {
		t.Fatal(err)
	}
	sw := &Sweeper{Config: config.Config{WorkspaceRoots: []string{dir}, Claude: true, ClaudeHelper: helper}, Spool: s}
	w := &Watcher{Sweeper: sw, SweepTimeout: 50 * time.Millisecond}
	w.poll(context.Background())

	v, err := s.GetHealth("last_sweep_error")
	if err != nil || !strings.Contains(v, "deadline exceeded") {
		t.Fatalf("timeout was not surfaced: %q, %v", v, err)
	}
	lastSuccess, err := s.GetHealth("last_sweep_success")
	if err != nil || lastSuccess != `"old"` {
		t.Fatalf("failed sweep advanced success: %q, %v", lastSuccess, err)
	}
}

func TestWatchJoinsActiveSweepOnShutdown(t *testing.T) {
	dir := t.TempDir()
	helper := filepath.Join(dir, "helper")
	marker := helper + ".started"
	if err := os.WriteFile(helper, []byte("#!/bin/sh\necho $$ > \"$0.started\"\nexec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	s, err := spool.Open(filepath.Join(dir, "spool.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	w := &Watcher{Sweeper: &Sweeper{Config: config.Config{WorkspaceRoots: []string{dir}, Claude: true, ClaudeHelper: helper}, Spool: s}}
	if err = s.SetHealth("last_sweep_error", "prior"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Watch(ctx, w, nil) }()
	assertReadCount(t, marker, 1)
	cancel()
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch did not shut down")
	}
	b, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	if err = syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("helper still running after shutdown: %v", err)
	}
	if result, healthErr := s.GetHealth("last_sweep_error"); healthErr != nil || result != `"prior"` {
		t.Fatalf("normal shutdown changed sweep health: %s, %v", result, healthErr)
	}
}

func TestWatchRegistersNewDirectoryTreesAndRetriesMissingRoots(t *testing.T) {
	f, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, err := spool.Open(filepath.Join(dir, "spool.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	w := Watcher{Sweeper: &Sweeper{Spool: s}}
	root := filepath.Join(dir, "sessions")
	link := filepath.Join(dir, "configured")
	if err = os.Symlink("sessions", link); err != nil {
		t.Fatal(err)
	}
	roots := watchRoots{link: ""}
	w.restoreWatches(t.Context(), f, roots)
	if roots[link] != "" {
		t.Fatal("missing root marked watched")
	}
	if msg, healthErr := s.HealthString("watch_error"); healthErr != nil || msg != "" {
		t.Fatalf("missing root reported an error: %q, %v", msg, healthErr)
	}
	if err = os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	w.restoreWatches(t.Context(), f, roots)
	if roots[link] != root || !slices.Contains(f.WatchList(), root) {
		t.Fatal("new root not registered")
	}
	year := filepath.Join(root, "2026")
	day := filepath.Join(year, "12", "29")
	if err = os.MkdirAll(day, 0700); err != nil {
		t.Fatal(err)
	}
	w.updateWatches(t.Context(), f, roots, fsnotify.Event{Name: year, Op: fsnotify.Create})
	if !slices.Contains(f.WatchList(), day) {
		t.Fatalf("nested directory omitted from %v", f.WatchList())
	}
	other := filepath.Join(dir, "elsewhere")
	if err = os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(day, "link")
	if err = os.Symlink(other, nested); err != nil {
		t.Fatal(err)
	}
	w.updateWatches(t.Context(), f, roots, fsnotify.Event{Name: nested, Op: fsnotify.Create})
	if slices.Contains(f.WatchList(), other) {
		t.Fatal("followed nested symlink")
	}
	w.updateWatches(t.Context(), f, roots, fsnotify.Event{Name: root, Op: fsnotify.Rename})
	if roots[link] != "" {
		t.Fatal("rename of the symlink target did not invalidate the watch")
	}
	w.restoreWatches(t.Context(), f, roots)
	if roots[link] != root {
		t.Fatal("watch not restored")
	}
	if err = os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	w.restoreWatches(t.Context(), f, roots)
	if list := f.WatchList(); !slices.Contains(list, other) || slices.Contains(list, day) || slices.Contains(list, root) {
		t.Fatalf("unexpected watches after retargeting: %v", list)
	}
}

func TestConcurrentTriggersCoalesceWithinEachSweep(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	trigger, stop := startSweepWorker(t.Context(), func(ctx context.Context) {
		select {
		case started <- struct{}{}:
		case <-ctx.Done():
			return
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	defer stop()
	trigger()
	for range 100 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("sweep did not start")
		}
		var events sync.WaitGroup
		for range 25 {
			events.Go(trigger)
		}
		events.Wait()
		select {
		case <-started:
			t.Fatal("overlapping sweeps")
		case release <- struct{}{}:
		}
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("missing follow-up sweep")
	}
	release <- struct{}{}
	select {
	case <-started:
		t.Fatal("extra follow-up sweep")
	case <-time.After(20 * time.Millisecond):
	}
}
