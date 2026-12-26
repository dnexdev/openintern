package board

import (
	"context"
	"fmt"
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

	// After a failed load the next one starts no sooner than a pause counted
	// from the failed load's start. The pause doubles with each further
	// failure.
	//
	// With no copy every request is an error, so the first retry is quick:
	// 1, 2, 4, 8, then every 10 seconds: six loads a minute at most, no more
	// than a file host that hangs gets anyway.
	retryWithoutCopy    = time.Second
	retryWithoutCopyMax = HTTPTimeout
	// With a copy to serve nobody is waiting: 30 seconds, 1, 2, 4 minutes,
	// then every 5 minutes.
	retryBehindCopy    = 30 * time.Second
	retryBehindCopyMax = 5 * time.Minute

	// failureEcho is how long after a failed load a newly arriving request
	// is answered with its error instead of starting the next load. It
	// covers calls made in a row by one request and nothing longer.
	failureEcho = 100 * time.Millisecond

	// loadLostAfter is when a running load is given up on. A load ends within
	// HTTPTimeout, so one older than this was suspended with its instance
	// (the platform may freeze it between requests) and its connection is
	// gone: it is replaced, never waited on.
	loadLostAfter = 2 * HTTPTimeout
)

// loadPolicy is how one file is kept.
type loadPolicy struct {
	refresh time.Duration
	// retry and retryMax space the loads while there is no copy.
	retry, retryMax time.Duration
	// ahead lets a request start a reload behind itself: near the end of the
	// interval, and after a failed check. Without it every load has a
	// request waiting for it.
	ahead bool
}

// loader keeps the copy of one published file. At most one load runs at a
// time, it is not tied to the request that started it, and every request
// that has to wait shares its result.
//
// A copy is served for at most the refresh interval after it was checked,
// the bound the site has always had. Past it, requests wait for a load and
// get the old copy only once a load has failed. A request waits at most
// HTTPTimeout for that, the time one attempt of its own could take.
type loader[T any] struct {
	mu        sync.Mutex
	value     T
	has       bool
	checkedAt time.Time // when the copy was confirmed, or kept after a failed check
	recheck   bool      // the copy was kept after a failed check
	failures  int       // loads failed in a row
	lastStart time.Time
	failedAt  time.Time
	err       error // the last load's error, nil after a success
	run       *loadRun
}

type loadRun struct {
	done     chan struct{} // closed when the load has ended
	replaced chan struct{} // closed when the load was given up as lost
	started  time.Time
	err      error // set before done is closed
	cancel   context.CancelFunc
}

func (l *loader[T]) get(ctx context.Context, now func() time.Time, p loadPolicy, load func(context.Context) (T, error)) (T, error) {
	var zero T
	var arrived time.Time // by the caller's clock
	var began time.Time   // when the waiting began, by the real clock
	var timer *time.Timer
	var waited *loadRun
	failed := false // a load failed while this request waited
	for {
		l.mu.Lock()
		t := now()
		if arrived.IsZero() {
			arrived = t
		}
		if waited != nil {
			select {
			case <-waited.done:
				failed = failed || waited.err != nil
			default:
			}
		}
		if age := since(t, l.checkedAt); l.has && age < p.refresh {
			if p.ahead && (l.recheck || age >= p.refresh-p.refresh/aheadFraction) && l.mayRetry(t, retryBehindCopy, retryBehindCopyMax) {
				l.start(t, false, p, now, load)
			}
			value := l.value
			l.mu.Unlock()
			return value, nil
		}
		if failed && time.Since(began) >= HTTPTimeout {
			// A load has failed and this request has waited as long as an
			// attempt of its own would have taken. A load that is only slow
			// never gets here: it is waited out.
			if !l.has {
				err := l.err
				l.mu.Unlock()
				if err == nil { // the load that failed was a replaced one
					err = context.DeadlineExceeded
				}
				return zero, err
			}
			// The old copy stands for one more interval, counted from when
			// the request arrived, as after any failed check.
			l.checkedAt, l.recheck = arrived, true
			value := l.value
			l.mu.Unlock()
			return value, nil
		}
		// No copy and the last load failed: answered from memory until the
		// next load is due. A request that was already waiting when it
		// failed goes on to the next load; one that arrives just after (the
		// home page asks three times in a row) does not start it.
		if !l.has && l.run == nil && l.err != nil && (!l.mayRetry(t, p.retry, p.retryMax) || waited == nil && since(t, l.failedAt) < failureEcho) {
			err := l.err
			l.mu.Unlock()
			return zero, err
		}
		waited = l.start(t, true, p, now, load)
		l.mu.Unlock()

		if timer == nil {
			timer = time.NewTimer(HTTPTimeout)
			defer timer.Stop()
			began = time.Now()
		}
		select {
		case <-waited.done:
		case <-waited.replaced:
		case <-timer.C:
		case <-ctx.Done():
			// The visitor left. The load carries on for the next one.
			l.mu.Lock()
			value, has := l.value, l.has
			l.mu.Unlock()
			if has {
				return value, nil
			}
			return zero, ctx.Err()
		}
	}
}

// since is how long ago then was: the longer of what the wall clock and the
// monotonic clock say. An instance suspended between requests may see only
// one of them move, and a clock set back must not make a copy younger.
func since(now, then time.Time) time.Duration {
	return max(now.Sub(then), now.Round(0).Sub(then.Round(0)))
}

// mayRetry reports whether enough time has passed since the last load began
// for another one, given how many have failed in a row. The caller holds l.mu.
func (l *loader[T]) mayRetry(t time.Time, pause, pauseMax time.Duration) bool {
	for i := 1; i < l.failures && pause < pauseMax; i++ {
		pause *= 2
	}
	return l.failures == 0 || since(t, l.lastStart) >= min(pause, pauseMax)
}

// start returns the running load, beginning one if there is none or the
// running one is lost. due says a request is waiting on it because there is
// no copy inside its interval. The caller holds l.mu.
func (l *loader[T]) start(t time.Time, due bool, p loadPolicy, now func() time.Time, load func(context.Context) (T, error)) *loadRun {
	if run := l.run; run != nil {
		if since(t, run.started) < loadLostAfter {
			return run
		}
		run.cancel()
		close(run.replaced)
	}
	ctx, cancel := context.WithCancel(context.Background())
	run := &loadRun{done: make(chan struct{}), replaced: make(chan struct{}), started: t, cancel: cancel}
	l.run, l.lastStart = run, t
	go func() {
		defer cancel()
		value, err := guarded(ctx, load)
		l.mu.Lock()
		run.err = err
		if l.run == run { // a replaced load's result is dropped: it may be the older one
			l.run = nil
			if err == nil {
				l.value, l.has, l.checkedAt = value, true, t
				l.recheck, l.failures, l.err = false, 0, nil
			} else {
				l.failures, l.err, l.failedAt = l.failures+1, err, now()
				if due && l.has {
					// As before: a failed check keeps the old copy for one
					// more interval.
					if since(now(), l.checkedAt) >= p.refresh {
						l.checkedAt = t
					}
					l.recheck = true
				}
			}
		}
		close(run.done) // under the lock: whoever holds it sees the load ended and its result together
		l.mu.Unlock()
	}()
	return run
}

// guarded runs load and turns a panic into a failed load. A load runs on its
// own goroutine, where a panic would end the process instead of one request.
func guarded[T any](ctx context.Context, load func(context.Context) (T, error)) (value T, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("load panicked: %v", r)
		}
	}()
	return load(ctx)
}
