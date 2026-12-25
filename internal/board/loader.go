package board

import (
	"context"
	"sync"
	"time"
)

const (
	// aheadFraction sets the refresh margin: in the last 1/aheadFraction of
	// the refresh interval (10 minutes of the hour) a request starts the
	// reload behind itself and answers from the copy it has, which is still
	// inside its interval. Wider would catch more requests but download the
	// file more often: this adds at most a fifth to the reloads.
	aheadFraction = 6

	// loadRetryPause spaces attempts after a failure: a failed reload that
	// ran behind a request is not started again sooner, and a failure with no
	// copy to fall back on is answered from memory for this long.
	loadRetryPause = 5 * time.Second

	// loadLostAfter is when a running load is given up on. A load ends within
	// HTTPTimeout, so one older than this was suspended with its instance
	// (the platform may freeze it between requests) and its connection is
	// gone: it is replaced, never waited on.
	loadLostAfter = 2 * HTTPTimeout
)

// loader keeps the copy of one published file. At most one load runs at a
// time, it is not tied to the request that started it, and every request
// that has to wait shares its result.
//
// A copy is served for at most the refresh interval after it was checked,
// the bound the site has always had. Past it, requests wait for the load
// and get the old copy only if the load fails.
type loader[T any] struct {
	mu        sync.Mutex
	value     T
	has       bool
	checkedAt time.Time // start of the load that last confirmed or kept the copy
	recheck   bool      // the copy was kept because a due load failed
	failedAt  time.Time
	err       error // the last load's error, nil after a success
	run       *loadRun
}

type loadRun struct {
	done    chan struct{} // closed when the load has ended
	started time.Time
	due     bool // started with no copy inside its interval
	settled bool // ended as the current load, not as a replaced one
	err     error
	cancel  context.CancelFunc
}

// get returns the copy. errorFor is how long a failure is answered from
// memory while there is no copy at all.
func (l *loader[T]) get(ctx context.Context, now func() time.Time, refresh, errorFor time.Duration, load func(context.Context) (T, error)) (T, error) {
	var zero T
	for {
		l.mu.Lock()
		// Wall clock: a suspended instance must not see its copy as younger than it is.
		t := now().Round(0)
		if age := t.Sub(l.checkedAt); l.has && age < refresh {
			if (l.recheck || age >= refresh-refresh/aheadFraction) && t.Sub(l.failedAt) >= loadRetryPause {
				l.start(t, false, now, load)
			}
			value := l.value
			l.mu.Unlock()
			return value, nil
		}
		if !l.has && l.err != nil && t.Sub(l.failedAt) < errorFor {
			err := l.err
			l.mu.Unlock()
			return zero, err
		}
		run := l.start(t, true, now, load)
		l.mu.Unlock()

		select {
		case <-run.done:
		case <-ctx.Done():
			return zero, ctx.Err()
		}
		l.mu.Lock()
		value, has, settled, err := l.value, l.has, run.due && run.settled, run.err
		l.mu.Unlock()
		if !settled {
			// The load was started inside the interval and failed after it,
			// or it was replaced: look again.
			continue
		}
		if has {
			return value, nil // the new copy, or the old one when the load failed
		}
		return zero, err
	}
}

// start returns the running load, beginning one if there is none or the
// running one is lost. The caller holds l.mu.
func (l *loader[T]) start(t time.Time, due bool, now func() time.Time, load func(context.Context) (T, error)) *loadRun {
	if run := l.run; run != nil {
		if t.Sub(run.started) < loadLostAfter {
			return run
		}
		run.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	run := &loadRun{done: make(chan struct{}), started: t, due: due, cancel: cancel}
	l.run = run
	go func() {
		defer cancel()
		value, err := load(ctx)
		l.mu.Lock()
		if l.run == run { // a replaced load's result is dropped: it may be the older one
			l.run = nil
			run.settled, run.err = true, err
			if err == nil {
				l.value, l.has, l.checkedAt = value, true, t
				l.recheck, l.failedAt, l.err = false, time.Time{}, nil
			} else {
				l.failedAt, l.err = now().Round(0), err
				if due {
					// As before: a failed check keeps the old copy for one
					// more interval. Requests now retry behind themselves.
					l.checkedAt, l.recheck = t, l.has
				}
			}
		}
		l.mu.Unlock()
		close(run.done)
	}()
	return run
}
