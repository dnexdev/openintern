package board

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const testRefresh = time.Hour

// fileHost stands in for the published file: every load blocks until the
// test answers it, or until the load is cancelled.
type fileHost struct {
	calls   atomic.Int32
	answers chan answer
}

type answer struct {
	value string
	err   error
}

func newFileHost() *fileHost { return &fileHost{answers: make(chan answer)} }

func (h *fileHost) load(ctx context.Context) (string, error) {
	h.calls.Add(1)
	select {
	case a := <-h.answers:
		return a.value, a.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (h *fileHost) answer(value string, err error) {
	h.answers <- answer{value, err}
	synctest.Wait()
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newTestClock() *testClock {
	return &testClock{t: time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type loaderFixture struct {
	t     *testing.T
	l     loader[string]
	host  *fileHost
	clock *testClock
}

func newLoaderFixture(t *testing.T) *loaderFixture {
	return &loaderFixture{t: t, host: newFileHost(), clock: newTestClock()}
}

func (f *loaderFixture) get(ctx context.Context) (string, error) {
	return f.l.get(ctx, f.clock.now, testRefresh, loadRetryPause, f.host.load)
}

type pending struct {
	done  chan struct{}
	value string
	err   error
}

// request runs get in the background and reports whether it has answered
// once everything that can run has run.
func (f *loaderFixture) request() *pending {
	p := &pending{done: make(chan struct{})}
	go func() {
		p.value, p.err = f.get(context.Background())
		close(p.done)
	}()
	synctest.Wait()
	return p
}

func (p *pending) answered() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (f *loaderFixture) wantWaiting(p *pending, when string) {
	f.t.Helper()
	if p.answered() {
		f.t.Fatalf("%s: answered %q, %v; want it to wait for the load", when, p.value, p.err)
	}
}

func (f *loaderFixture) want(p *pending, value string, when string) {
	f.t.Helper()
	if !p.answered() || p.err != nil || p.value != value {
		f.t.Fatalf("%s: answered=%v %q, %v; want %q", when, p.answered(), p.value, p.err, value)
	}
}

func (f *loaderFixture) wantLoads(n int32, when string) {
	f.t.Helper()
	if got := f.host.calls.Load(); got != n {
		f.t.Fatalf("%s: %d loads, want %d", when, got, n)
	}
}

// loaded returns a fixture holding the copy "v1", checked at the clock's
// current time.
func loaded(t *testing.T) *loaderFixture {
	f := newLoaderFixture(t)
	p := f.request()
	f.host.answer("v1", nil)
	f.want(p, "v1", "first load")
	return f
}

func TestLoaderSharesTheFirstLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newLoaderFixture(t)
		var waiting []*pending
		for range 20 {
			waiting = append(waiting, f.request())
		}
		f.wantLoads(1, "20 requests, no copy")
		f.host.answer("v1", nil)
		for _, p := range waiting {
			f.want(p, "v1", "shared first load")
		}
		f.clock.add(testRefresh - testRefresh/aheadFraction - time.Second)
		f.want(f.request(), "v1", "before the margin")
		f.wantLoads(1, "before the margin")
	})
}

func TestLoaderRemembersFailureWithoutCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newLoaderFixture(t)
		hang := errors.New("host hung")
		a, b, c := f.request(), f.request(), f.request()
		f.wantLoads(1, "three requests at once")
		f.host.answer("", hang)
		for _, p := range []*pending{a, b, c} {
			if !p.answered() || !errors.Is(p.err, hang) {
				t.Fatalf("waiter: answered=%v err=%v, want the shared failure", p.answered(), p.err)
			}
		}
		// The home page asks three times in one request: no second attempt.
		f.clock.add(loadRetryPause - time.Millisecond)
		if p := f.request(); !p.answered() || !errors.Is(p.err, hang) {
			t.Fatalf("inside the pause: answered=%v err=%v, want the remembered failure", p.answered(), p.err)
		}
		f.wantLoads(1, "inside the pause")

		f.clock.add(time.Millisecond)
		p := f.request()
		f.wantWaiting(p, "after the pause")
		f.wantLoads(2, "after the pause")
		f.host.answer("v1", nil)
		f.want(p, "v1", "recovered")
	})
}

func TestLoaderRefreshesAheadInTheMargin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := loaded(t)
		f.clock.add(testRefresh - testRefresh/aheadFraction)
		// A burst inside the margin: all answered at once, one load behind them.
		for range 20 {
			f.want(f.request(), "v1", "in the margin")
		}
		f.wantLoads(2, "in the margin")
		f.host.answer("v2", nil)
		f.want(f.request(), "v2", "after the reload")

		// The new copy's hour runs from when its load started.
		f.clock.add(testRefresh - testRefresh/aheadFraction - time.Second)
		f.want(f.request(), "v2", "before the next margin")
		f.wantLoads(2, "before the next margin")
	})
}

// The takedown bound: a copy older than the interval is not served while a
// load is running, however long the load takes.
func TestLoaderWaitsOnceTheCopyExpired(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := loaded(t)
		f.clock.add(testRefresh)
		var waiting []*pending
		for range 20 {
			waiting = append(waiting, f.request())
		}
		f.wantLoads(2, "burst at expiry")
		time.Sleep(HTTPTimeout - time.Second) // real waiting, clock still: the load is merely slow
		for _, p := range waiting {
			f.wantWaiting(p, "expired copy, load running")
		}
		f.host.answer("v2", nil)
		for _, p := range waiting {
			f.want(p, "v2", "after the load")
		}
	})
}

// A load that started in the margin does not excuse serving the copy past
// its hour either.
func TestLoaderWaitsForAheadLoadPastExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := loaded(t)
		f.clock.add(testRefresh - time.Second)
		f.want(f.request(), "v1", "in the margin")
		f.clock.add(time.Second)
		p := f.request()
		f.wantWaiting(p, "expired while the reload runs")
		f.wantLoads(2, "joined the running reload")

		// It fails: that attempt began before expiry, so a new one is made
		// before the old copy is used.
		f.host.answer("", errors.New("dropped"))
		f.wantWaiting(p, "after the early reload failed")
		f.wantLoads(3, "a load that starts after expiry")
		f.host.answer("v2", nil)
		f.want(p, "v2", "second load")
	})
}

func TestLoaderFailedAheadLoadDoesNotExtendTheCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := loaded(t)
		f.clock.add(testRefresh - testRefresh/aheadFraction)
		f.want(f.request(), "v1", "in the margin")
		f.host.answer("", errors.New("HTTP 500"))

		f.clock.add(loadRetryPause - time.Second)
		f.want(f.request(), "v1", "margin, right after the failure")
		f.wantLoads(2, "no retry inside the pause")
		f.clock.add(time.Second)
		f.want(f.request(), "v1", "margin, after the pause")
		f.wantLoads(3, "retry behind the request")
		f.host.answer("", errors.New("HTTP 500"))

		f.clock.add(testRefresh / aheadFraction) // past the hour
		p := f.request()
		f.wantWaiting(p, "expired after failed early reloads")
		f.host.answer("v2", nil)
		f.want(p, "v2", "load at expiry")
	})
}

func TestLoaderFallsBackToOldCopyOnFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := loaded(t)
		f.clock.add(2 * testRefresh)
		a, b := f.request(), f.request()
		f.wantWaiting(a, "expired")
		f.host.answer("", errors.New("connection reset"))
		f.want(a, "v1", "fallback")
		f.want(b, "v1", "fallback, second waiter")

		// The old copy now stands for another interval, as it always has;
		// what is new is that requests retry behind themselves.
		f.want(f.request(), "v1", "right after the failure")
		f.wantLoads(2, "inside the pause")
		f.clock.add(loadRetryPause)
		f.want(f.request(), "v1", "after the pause")
		f.wantLoads(3, "retry behind the request")
		f.host.answer("v2", nil)
		f.want(f.request(), "v2", "after the retry")

		// Without a successful retry the kept copy expires again.
		f.clock.add(testRefresh)
		p := f.request()
		f.host.answer("", errors.New("connection reset"))
		f.want(p, "v2", "second fallback")
		f.clock.add(testRefresh)
		p = f.request()
		f.wantWaiting(p, "kept copy past its extra interval")
		f.host.answer("v3", nil)
		f.want(p, "v3", "third load")
	})
}

// An instance frozen between requests: the load it left running is dead when
// it wakes. The next request replaces it and does not wait on it.
func TestLoaderReplacesLoadLostToFreeze(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := loaded(t)
		f.clock.add(testRefresh - time.Minute)
		f.want(f.request(), "v1", "in the margin")
		f.wantLoads(2, "reload behind the request")

		// Short of the limit the running load is still trusted.
		f.clock.add(loadLostAfter - time.Second)
		f.want(f.request(), "v1", "still in the margin")
		f.wantLoads(2, "load still trusted")

		f.clock.add(30 * time.Minute) // frozen; the copy expired meanwhile
		p := f.request()
		f.wantLoads(3, "lost load replaced")
		f.wantWaiting(p, "expired copy")
		f.host.answer("v2", nil)
		f.want(p, "v2", "replacement load")
		f.want(f.request(), "v2", "afterwards")
		f.wantLoads(3, "afterwards")
	})
}

func TestLoaderDropsResultOfReplacedLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := newTestClock()
		var l loader[string]
		release := make(chan struct{})
		var calls atomic.Int32
		load := func(ctx context.Context) (string, error) {
			if calls.Add(1) == 1 {
				<-release // ignores cancellation, answers late
				return "stale", nil
			}
			return "fresh", nil
		}
		first := make(chan string, 1)
		go func() {
			value, _ := l.get(context.Background(), clock.now, testRefresh, loadRetryPause, load)
			first <- value
		}()
		synctest.Wait()
		clock.add(loadLostAfter)
		value, err := l.get(context.Background(), clock.now, testRefresh, loadRetryPause, load)
		if err != nil || value != "fresh" {
			t.Fatalf("replacement = %q, %v", value, err)
		}
		close(release)
		synctest.Wait()
		if got := <-first; got != "fresh" {
			t.Fatalf("waiter on the replaced load got %q, want fresh", got)
		}
		if value, _ := l.get(context.Background(), clock.now, testRefresh, loadRetryPause, load); value != "fresh" {
			t.Fatalf("late answer of the replaced load was kept: %q", value)
		}
	})
}

func TestLoaderLoadOutlivesItsRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newLoaderFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		gone := make(chan error, 1)
		go func() {
			_, err := f.get(ctx)
			gone <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-gone; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled request: %v", err)
		}
		p := f.request()
		f.wantLoads(1, "second request joins the same load")
		f.host.answer("v1", nil)
		f.want(p, "v1", "load survived the first request")
	})
}
