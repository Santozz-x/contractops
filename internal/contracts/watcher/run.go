package watcher

import (
	"context"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"

	"contractops/internal/storage"
)

// Run implements Watcher. It tries to become the cluster-wide singleton and,
// while it holds the lock, reloads on file notifications and on a poll timer.
// If the lock is lost or never obtained it keeps trying; it returns only when ctx ends.
func (w *watcherImpl) Run(ctx context.Context) error {
	for ctx.Err() == nil {
		lease, ok, err := w.Locker.TryLock(ctx, w.cfg.LockName, w.cfg.LockPing)
		if err != nil || !ok {
			if err != nil && ctx.Err() == nil {
				w.Log.Warn("watcher: cannot take the singleton lock", "error_kind", "storage")
			}
			if serr := w.Clock.Sleep(ctx, w.cfg.PollInterval); serr != nil {
				return nil
			}
			continue
		}
		w.Log.Info("watcher: singleton lock acquired")
		w.lead(ctx, lease)
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_ = lease.Release(rctx)
		cancel()
		w.Log.Info("watcher: singleton lock released")
	}
	return nil
}

// lead runs the reload loop while the lease is held.
func (w *watcherImpl) lead(ctx context.Context, lease storage.Lease) {
	events := make(chan struct{}, 1)
	stopFS := w.watchFile(events)
	defer stopFS()

	for {
		rep, err := w.Reload(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			w.Log.Warn("watcher: pass failed; keeping last good registry")
		case err == nil:
			for _, r := range rep.Results {
				if r.Outcome == OutcomeActivated {
					w.Log.Info("watcher: contract activated", "name", r.Name, "change", string(r.Change))
				}
			}
		}

		wait := w.cfg.PollInterval
		w.mu.Lock()
		if w.lastPending || err != nil {
			wait = w.cfg.DeferRetry
		}
		w.mu.Unlock()

		select {
		case <-ctx.Done():
			return
		case <-lease.Lost():
			w.Log.Warn("watcher: singleton lock lost; stopping until it is re-acquired")
			return
		case <-events:
			// Debounce: keep waiting until the file has been quiet for Debounce.
			for quiet := false; !quiet; {
				select {
				case <-events:
				case <-w.Clock.After(w.cfg.Debounce):
					quiet = true
				case <-ctx.Done():
					return
				case <-lease.Lost():
					return
				}
			}
		case <-w.Clock.After(wait):
		}
	}
}

// watchFile subscribes to changes of the artifact file's directory (the file
// itself may be replaced by rename, which a file-level watch would miss) and
// signals on events. Failure to watch is not fatal: polling still works.
func (w *watcherImpl) watchFile(out chan<- struct{}) (stop func()) {
	fr, ok := w.Reader.(FileReader)
	if !ok {
		return func() {}
	}
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		w.Log.Warn("watcher: file notifications unavailable; polling only")
		return func() {}
	}
	abs, err := filepath.Abs(fr.Path)
	if err != nil {
		_ = fsw.Close()
		return func() {}
	}
	if err := fsw.Add(filepath.Dir(abs)); err != nil {
		_ = fsw.Close()
		w.Log.Warn("watcher: cannot watch the artifacts directory; polling only")
		return func() {}
	}
	base := filepath.Base(abs)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case ev, ok := <-fsw.Events:
				if !ok {
					return
				}
				if filepath.Base(ev.Name) == base {
					select {
					case out <- struct{}{}:
					default:
					}
				}
			case _, ok := <-fsw.Errors:
				if !ok {
					return
				}
			}
		}
	}()
	return func() {
		_ = fsw.Close()
		<-done
	}
}
