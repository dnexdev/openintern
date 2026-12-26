package board

import (
	"context"
	"errors"
	"strconv"
	"strings"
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

var testPolicy = loadPolicy{refresh: testRefresh, retry: retryWithoutCopy, retryMax: retryWithoutCopyMax, ahead: true}

type loaderFixture struct {
	t      *testing.T
	l      loader[string]
	host   *fileHost
	clock  *testClock
	policy loadPolicy
}

func newLoaderFixture(t *testing.T) *loaderFixture {
	return &loaderFixture{t: t, host: newFileHost(), clock: newTestClock(), policy: testPolicy}
}

func (f *loaderFixture) get(ctx context.Context) (string, error) {
	return f.l.get(ctx, f.clock.now, f.policy, f.host.load)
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
		f.clock.add(retryWithoutCopy - time.Millisecond)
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

// While the file host stays down and there is no copy, loads start 1, 2, 4,
// 8 and then every 10 seconds after the previous one: six a minute at most.
func TestLoaderSpacesLoadsWithoutCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newLoaderFixture(t)
		down := errors.New("HTTP 500")
		var starts []time.Duration
		for elapsed := time.Duration(0); elapsed <= 2*time.Minute; elapsed += 100 * time.Millisecond {
			before := f.host.calls.Load()
			p := f.request()
			if f.host.calls.Load() != before {
				starts = append(starts, elapsed)
				f.host.answer("", down)
			}
			if !p.answered() || !errors.Is(p.err, down) {
				t.Fatalf("at %v: answered=%v err=%v", elapsed, p.answered(), p.err)
			}
			f.clock.add(100 * time.Millisecond)
		}
		want := []time.Duration{0, 1, 3, 7, 15, 25, 35, 45, 55, 65, 75, 85, 95, 105, 115}
		if len(starts) != len(want) {
			t.Fatalf("loads began at %v, want %v s", starts, want)
		}
		for i := range want {
			if starts[i] != want[i]*time.Second {
				t.Fatalf("loads began at %v, want %v s", starts, want)
			}
		}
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
		time.Sleep(3 * HTTPTimeout) // the load is slow, it has not failed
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

		f.clock.add(retryBehindCopy - time.Second)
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
		f.clock.add(retryBehindCopy)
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
			value, _ := l.get(context.Background(), clock.now, testPolicy, load)
			first <- value
		}()
		synctest.Wait()
		clock.add(loadLostAfter)
		value, err := l.get(context.Background(), clock.now, testPolicy, load)
		if err != nil || value != "fresh" {
			t.Fatalf("replacement = %q, %v", value, err)
		}
		// The request that was waiting on the lost load moves on at once,
		// though that load has still not returned.
		synctest.Wait()
		select {
		case got := <-first:
			if got != "fresh" {
				t.Fatalf("waiter on the replaced load got %q, want fresh", got)
			}
		default:
			t.Fatal("waiter is still waiting on the replaced load")
		}
		close(release)
		synctest.Wait()
		if value, _ := l.get(context.Background(), clock.now, testPolicy, load); value != "fresh" {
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

// A load that panics is a failed load: the process survives, the loader is
// not left locked, and the next load works.
func TestLoaderSurvivesPanickingLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := newTestClock()
		var l loader[string]
		var calls atomic.Int32
		load := func(context.Context) (string, error) {
			if calls.Add(1) == 1 {
				panic("transport blew up")
			}
			return "v1", nil
		}
		if _, err := l.get(context.Background(), clock.now, testPolicy, load); err == nil || !strings.Contains(err.Error(), "transport blew up") {
			t.Fatalf("panicking load: %v, want it reported as an error", err)
		}
		clock.add(retryWithoutCopy)
		if value, err := l.get(context.Background(), clock.now, testPolicy, load); err != nil || value != "v1" {
			t.Fatalf("after the panic: %q, %v", value, err)
		}
	})
}

// The visitor whose request waits for the reload leaves: the old copy is
// what that request gets, as before, and the load still serves the next one.
func TestLoaderLeavingVisitorGetsOldCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := loaded(t)
		f.clock.add(testRefresh + time.Minute)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		value, err := f.get(ctx)
		if err != nil || value != "v1" {
			t.Fatalf("visitor left: %q, %v; want the old copy", value, err)
		}
		p := f.request()
		f.wantWaiting(p, "next request, copy expired")
		f.wantLoads(2, "the same load")
		f.host.answer("v2", nil)
		f.want(p, "v2", "next request")
	})
}

// timedHost answers each load by the real clock: after its delay, or with
// the HTTP timeout's error when it hangs.
type timedHost struct {
	mu     sync.Mutex
	starts []time.Duration
	began  time.Time
	mode   func(since time.Duration) (value string, delay time.Duration, hang bool)
}

var errHostTimeout = errors.New("timeout awaiting response")

func (h *timedHost) load(ctx context.Context) (string, error) {
	since := time.Since(h.began)
	h.mu.Lock()
	h.starts = append(h.starts, since)
	h.mu.Unlock()
	value, delay, hang := h.mode(since)
	if hang {
		delay = HTTPTimeout
	}
	select {
	case <-time.After(delay):
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if hang {
		return "", errHostTimeout
	}
	return value, nil
}

func (h *timedHost) loads() []time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]time.Duration(nil), h.starts...)
}

type timedAnswer struct {
	value  string
	err    error
	waited time.Duration
}

// timedRequests runs one request at each offset and returns their answers.
func timedRequests(l *loader[string], host *timedHost, p loadPolicy, at ...time.Duration) []timedAnswer {
	out := make([]timedAnswer, len(at))
	var wg sync.WaitGroup
	for i, offset := range at {
		wg.Go(func() {
			time.Sleep(time.Until(host.began.Add(offset)))
			asked := time.Now()
			value, err := l.get(context.Background(), time.Now, p, host.load)
			out[i] = timedAnswer{value, err, time.Since(asked)}
		})
	}
	wg.Wait()
	time.Sleep(2 * HTTPTimeout) // let a reload still running behind the last request end
	return out
}

// The file host hangs from minute 54 to 62 with a copy in hand. The request
// just after the hour joins a reload begun in the margin, sees it fail, and
// must not wait longer than one attempt of its own would have taken.
func TestLoaderWaitNeverExceedsOneAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := &timedHost{began: time.Now(), mode: func(since time.Duration) (string, time.Duration, bool) {
			return "copy of " + since.String(), 300 * time.Millisecond, since >= 54*time.Minute && since < 62*time.Minute
		}}
		var l loader[string]
		const m, sec = time.Minute, time.Second
		answers := timedRequests(&l, host, testPolicy, 0, 55*m, 59*m+58*sec, 60*m+1*sec, 60*m+12*sec, 60*m+30*sec, 61*m, 62*m+sec, 63*m)
		for i, a := range answers {
			if a.err != nil || a.waited > HTTPTimeout {
				t.Fatalf("request %d: %+v; no request may fail or wait past %v", i, a, HTTPTimeout)
			}
		}
		if a := answers[3]; a.waited != HTTPTimeout || a.value != "copy of 0s" {
			t.Fatalf("request after the hour: %+v; want the old copy after %v", a, HTTPTimeout)
		}
		for i, a := range answers[4:8] {
			if a.waited != 0 || a.value != "copy of 0s" {
				t.Fatalf("request %d after the failed check: %+v; want the old copy at once", i+4, a)
			}
		}
		if starts := host.loads(); len(starts) > 5 {
			t.Fatalf("loads began at %v; the file host must not be asked more than a few times", starts)
		}
	})
}

// No copy yet and the file host hangs for its first second only: the
// requests that were waiting on the hung attempt get a second one.
func TestLoaderShortHangWithoutCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := &timedHost{began: time.Now(), mode: func(since time.Duration) (string, time.Duration, bool) {
			return "v1", 300 * time.Millisecond, since < time.Second
		}}
		var l loader[string]
		var at []time.Duration
		for offset := time.Duration(0); offset < 20*time.Second; offset += 700 * time.Millisecond {
			at = append(at, offset)
		}
		answers := timedRequests(&l, host, testPolicy, at...)
		failed := 0
		for i, a := range answers {
			if a.waited > HTTPTimeout+300*time.Millisecond {
				t.Fatalf("request at %v waited %v", at[i], a.waited)
			}
			if a.err != nil {
				failed++
			}
		}
		if failed != 1 || answers[0].err == nil {
			t.Fatalf("%d requests failed, want only the first", failed)
		}
		if starts := host.loads(); len(starts) != 2 {
			t.Fatalf("loads began at %v, want 2", starts)
		}
	})
}

// No copy and the file host hangs throughout: every request is answered
// within one attempt's time, and the host is asked at most 6 times a minute.
func TestLoaderLongHangWithoutCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := &timedHost{began: time.Now(), mode: func(time.Duration) (string, time.Duration, bool) { return "", 0, true }}
		var l loader[string]
		var at []time.Duration
		for offset := time.Duration(0); offset < 2*time.Minute; offset += 250 * time.Millisecond {
			at = append(at, offset)
		}
		for i, a := range timedRequests(&l, host, testPolicy, at...) {
			if a.err == nil || a.waited > HTTPTimeout {
				t.Fatalf("request at %v: %+v", at[i], a)
			}
		}
		starts := host.loads()
		for i := 1; i < len(starts); i++ {
			if starts[i]-starts[i-1] < HTTPTimeout {
				t.Fatalf("loads began at %v: closer than %v", starts, HTTPTimeout)
			}
		}
	})
}

// With a copy and the file host down, reloads behind requests begin 30 s,
// 1, 2, 4 and then every 5 minutes after the previous one.
func TestLoaderSpacesReloadsBehindCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := loaded(t)
		f.clock.add(testRefresh)
		p := f.request()
		f.host.answer("", errors.New("HTTP 500"))
		f.want(p, "v1", "failed check")
		var starts []time.Duration
		for elapsed := time.Second; elapsed <= 30*time.Minute; elapsed += time.Second {
			f.clock.add(time.Second)
			before := f.host.calls.Load()
			f.want(f.request(), "v1", "kept copy")
			if f.host.calls.Load() != before {
				starts = append(starts, elapsed)
				f.host.answer("", errors.New("HTTP 500"))
			}
		}
		want := []time.Duration{30, 90, 210, 450, 750, 1050, 1350, 1650}
		if len(starts) != len(want) {
			t.Fatalf("reloads began at %v, want %v s", starts, want)
		}
		for i := range want {
			if starts[i] != want[i]*time.Second {
				t.Fatalf("reloads began at %v, want %v s", starts, want)
			}
		}
	})
}

// With reloads behind requests switched off, a load only ever runs with a
// request waiting for it: nothing in the margin, nothing after a failed check.
func TestLoaderWithoutReloadAhead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := loaded(t)
		f.policy.ahead = false
		f.clock.add(testRefresh - time.Second)
		f.want(f.request(), "v1", "in the margin")
		f.wantLoads(1, "in the margin")

		f.clock.add(time.Second)
		p := f.request()
		f.wantWaiting(p, "expired")
		f.host.answer("", errors.New("HTTP 500"))
		f.want(p, "v1", "failed check")
		f.clock.add(testRefresh - time.Second)
		f.want(f.request(), "v1", "kept copy")
		f.wantLoads(2, "kept copy")

		f.clock.add(time.Second)
		p = f.request()
		f.wantWaiting(p, "kept copy expired")
		f.host.answer("v2", nil)
		f.want(p, "v2", "reloaded")
	})
}

// The worst case on a platform that freezes the instance after each
// response: no reload begun behind a request ever finishes. Every request
// then gets what it got before reloads ran ahead: the copy inside its hour,
// and a load it waits for after it.
func TestLoaderEveryBackgroundLoadLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := loaded(t)
		version := 1
		for hour := range 3 {
			f.clock.add(testRefresh - 5*time.Minute)
			was := f.host.calls.Load()
			f.want(f.request(), "v"+strconv.Itoa(version), "in the margin")
			f.wantLoads(was+1, "reload begun behind the request") // and frozen: never answered

			f.clock.add(6 * time.Minute)
			p := f.request()
			f.wantWaiting(p, "after the hour")
			f.wantLoads(was+2, "the frozen load is replaced")
			version++
			f.host.answer("v"+strconv.Itoa(version), nil)
			f.want(p, "v"+strconv.Itoa(version), "hour "+strconv.Itoa(hour))
		}
	})
}

// The home page asks for the dump three times in one request. With no copy
// and a hanging file host that is one attempt, not three.
func TestLoaderCallsInARowShareOneFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := &timedHost{began: time.Now(), mode: func(time.Duration) (string, time.Duration, bool) { return "", 0, true }}
		var l loader[string]
		for range 3 {
			if _, err := l.get(context.Background(), time.Now, testPolicy, host.load); !errors.Is(err, errHostTimeout) {
				t.Fatalf("err = %v", err)
			}
		}
		if elapsed := time.Since(host.began); elapsed != HTTPTimeout {
			t.Fatalf("three calls took %v, want %v", elapsed, HTTPTimeout)
		}
		if starts := host.loads(); len(starts) != 1 {
			t.Fatalf("loads began at %v, want one", starts)
		}
	})
}

// With reloads behind requests off, a load can still outlive the request
// that started it, when that visitor leaves. If the instance is then frozen
// and the load never ends, the next request replaces it and waits for a
// fresh one, which is what it always did after the hour.
func TestLoaderAbandonedLoadLostWithoutReloadAhead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := loaded(t)
		f.policy.ahead = false
		f.clock.add(testRefresh)
		ctx, cancel := context.WithCancel(context.Background())
		left := make(chan string, 1)
		go func() {
			value, _ := f.get(ctx)
			left <- value
		}()
		synctest.Wait()
		cancel()
		if got := <-left; got != "v1" {
			t.Fatalf("leaving visitor got %q", got)
		}
		f.wantLoads(2, "the load goes on without its request")

		f.clock.add(30 * time.Minute) // frozen: the load never answered
		p := f.request()
		f.wantLoads(3, "lost load replaced")
		f.wantWaiting(p, "expired copy")
		f.host.answer("v2", nil)
		f.want(p, "v2", "replacement load")
	})
}
