package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

type Watcher struct {
	Sweeper      *Sweeper
	SweepTimeout time.Duration
}

// A single worker and one buffered trigger serialize sweeps and coalesce
// activity during a sweep into exactly one follow-up.
func Watch(ctx context.Context, w *Watcher, paths []string) error {
	f, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	trigger, stop := startSweepWorker(ctx, w.poll)
	defer stop() // The caller may close the spool and release the lock on return.
	return w.listen(ctx, f, paths, trigger)
}

func startSweepWorker(ctx context.Context, poll func(context.Context)) (trigger, stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	var worker sync.WaitGroup
	pending := make(chan struct{}, 1)
	worker.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-pending:
				if ctx.Err() != nil {
					return
				}
				poll(ctx)
			}
		}
	})
	stop = func() { cancel(); worker.Wait() }
	trigger = func() {
		select {
		case pending <- struct{}{}:
		default:
		}
	}

	return trigger, stop
}

func (w *Watcher) poll(ctx context.Context) {
	timeout := w.SweepTimeout
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	w.Sweeper.note("last_poll", time.Now())
	_ = w.Sweeper.Sweep(ctx, SweepOptions{})
}

func (w *Watcher) listen(ctx context.Context, f *fsnotify.Watcher, paths []string, trigger func()) error {
	active := pollInterval(w.Sweeper.Config.ActivePollSeconds, 15*time.Second)
	idle := pollInterval(w.Sweeper.Config.IdlePollSeconds, 5*time.Minute)
	poll := time.NewTimer(0) // Startup catch-up.
	defer poll.Stop()
	debounce := time.NewTimer(0)
	debounce.Stop()
	defer debounce.Stop()

	lastChange := time.Now()
	const idleAfter = 10 * time.Minute
	roots := make(watchRoots, len(paths))
	for _, path := range paths {
		roots[filepath.Clean(path)] = ""
	}
	w.Sweeper.note("watch_error", nil)
	for {
		select {
		case <-ctx.Done():
			return nil
		case err, ok := <-f.Errors:
			if !ok {
				return errors.New("filesystem watcher stopped")
			}
			// An overflow can hide directory creation, so rebuild watches.
			w.Sweeper.note("watch_error", err.Error())
			roots.invalidate()
		case ev, ok := <-f.Events:
			if !ok {
				return errors.New("filesystem watcher stopped")
			}
			w.updateWatches(ctx, f, roots, ev)
			if time.Since(lastChange) > idleAfter {
				poll.Reset(active)
			}
			lastChange = time.Now()
			debounce.Reset(2 * time.Second)
		case <-debounce.C:
			trigger()
		case now := <-poll.C:
			w.restoreWatches(ctx, f, roots)
			debounce.Stop()
			trigger()
			if now.Sub(lastChange) > idleAfter {
				poll.Reset(idle)
			} else {
				poll.Reset(active)
			}
		}
	}
}

func pollInterval(seconds int, fallback time.Duration) time.Duration {
	if seconds <= 0 {
		return fallback
	}
	return time.Duration(seconds) * time.Second
}

// Map each configured path to the actual directory receiving events.
// An empty value means the watch must be retried on the next poll.
type watchRoots map[string]string

func (roots watchRoots) invalidate() {
	for path := range roots {
		roots[path] = ""
	}
}

// A symlink can be retargeted without any event on the previous directory.
// Keep watches shared by another configured root.
func (roots watchRoots) detach(f *fsnotify.Watcher, path string) {
	old := roots[path]
	roots[path] = ""
	if old == "" {
		return
	}
	for _, dir := range f.WatchList() {
		if underRoot(old, dir) && !roots.contains(dir) {
			_ = f.Remove(dir)
		}
	}
}

func (roots watchRoots) contains(dir string) bool {
	for _, target := range roots {
		if target != "" && underRoot(target, dir) {
			return true
		}
	}
	return false
}

func underRoot(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}

func (w *Watcher) updateWatches(ctx context.Context, f *fsnotify.Watcher, roots watchRoots, ev fsnotify.Event) {
	if ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename) {
		for path, target := range roots {
			if target == ev.Name {
				roots.detach(f, path)
			}
		}
	}
	if ev.Has(fsnotify.Create) {
		if err := watchTree(ctx, f, ev.Name); err != nil && !errors.Is(err, os.ErrNotExist) {
			w.Sweeper.noteError(ctx, "watch_error", err)
			roots.invalidate()
		}
	}
}

func (w *Watcher) restoreWatches(ctx context.Context, f *fsnotify.Watcher, roots watchRoots) {
	var failures []error
	retried := false
	for root, watched := range roots {
		target, err := filepath.EvalSymlinks(root)
		if err == nil && target == watched {
			continue
		}
		retried = true
		roots.detach(f, root)
		if err == nil {
			err = watchTree(ctx, f, target)
			if err == nil {
				roots[root] = target
			}
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, err)
		}
	}
	if retried {
		w.Sweeper.noteError(ctx, "watch_error", errors.Join(failures...))
	}
}

// Providers create new project and date directories throughout the daemon's
// lifetime. Register directories only. fsnotify handles file events per platform.
func watchTree(ctx context.Context, f *fsnotify.Watcher, root string) error {
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			return f.Add(path)
		}
		return nil
	})
}
