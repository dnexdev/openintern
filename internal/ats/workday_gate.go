package ats

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/dnexdev/openintern/internal/fetch"
)

// Workday rate-limits a client across all of its tenants and answers a
// burst with 429. So every Workday request goes through one gate: one
// request at a time, a pause after each response, and when Workday answers
// 429 the whole client waits before it asks for the same page again. A
// board that was throttled part-way keeps the pages it already read.
//
// When Workday keeps answering 429 the gate closes: the rest of the run asks
// Workday for nothing more and the boards left fail as throttled, which
// retires nothing (CONTRIBUTING.md, "Failed runs retire nothing").
const (
	// workdayInterval is the pause between a Workday response and the next
	// Workday request, to any tenant.
	workdayInterval = time.Second
	// After a 429 the pause is this for the rest of the run.
	workdayMaxInterval = 2 * time.Second
	// workdayMaxCoolDown is the longest single wait the gate sits out. A
	// Retry-After beyond it closes the gate instead.
	workdayMaxCoolDown = 5 * time.Minute
	// workdayCoolDownBudget is all the waiting on 429s one run may do.
	workdayCoolDownBudget = 15 * time.Minute
	// workdayRunBudget is how long after its first Workday request a run may
	// keep asking Workday. The Ingest job is cancelled at 180 minutes and
	// would publish nothing; this leaves room for the other boards.
	workdayRunBudget = 100 * time.Minute
	// workdayNetworkRetries is how often a request is repeated after a
	// network error or a 5xx.
	workdayNetworkRetries = 2
)

// workdayCoolDowns are the waits after the first, second, ... 429 in a row.
// A longer Retry-After replaces the wait. One more 429 after the last wait
// closes the gate.
var workdayCoolDowns = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute}

type workdayGate struct {
	// mu is held for a whole request and for every wait, so Workday sees
	// one request at a time however many boards and details are in flight.
	mu       sync.Mutex
	interval time.Duration
	next     time.Time // no request before this
	started  time.Time // first request of the run
	refusals int       // 429s in a row
	cooled   time.Duration
	closed   string // why the run asks Workday nothing more; "" while open

	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
	logf  func(format string, args ...any)
}

func newWorkdayGate() *workdayGate {
	return &workdayGate{
		interval: workdayInterval,
		now:      time.Now,
		sleep:    pause,
		logf: func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, "[workday] "+format+"\n", args...)
		},
	}
}

// workdayRunGate is the gate of this process: an ingest run is one process.
var workdayRunGate = newWorkdayGate()

type workdayGateKey struct{}

// withWorkdayGate makes Workday requests under ctx use g (tests).
func withWorkdayGate(ctx context.Context, g *workdayGate) context.Context {
	return context.WithValue(ctx, workdayGateKey{}, g)
}

func workdayGateFrom(ctx context.Context) *workdayGate {
	if g, ok := ctx.Value(workdayGateKey{}).(*workdayGate); ok && g != nil {
		return g
	}
	return workdayRunGate
}

// workdayJSON is getJSON for a Workday URL, through the gate. fetch makes a
// single attempt: its quick retries would be the burst Workday throttles.
func workdayJSON(ctx context.Context, rawURL string, opts fetch.Options) (any, error) {
	opts.Attempts = 1
	return workdayGateFrom(ctx).do(ctx, rawURL, func() (any, error) {
		return getJSON(ctx, rawURL, opts)
	})
}

func (g *workdayGate) do(ctx context.Context, rawURL string, call func() (any, error)) (any, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	networkTries := 0
	for {
		if g.closed == "" && !g.started.IsZero() && g.now().Sub(g.started) > workdayRunBudget {
			g.close("this run's time for Workday ran out")
		}
		if g.closed != "" {
			return nil, fetch.NewFailure(fetch.KindThrottled, g.closed+"; not asked: "+rawURL, 0)
		}
		if d := g.next.Sub(g.now()); d > 0 {
			if err := g.sleep(ctx, d); err != nil {
				return nil, err
			}
		}
		if g.started.IsZero() {
			g.started = g.now()
		}
		v, err := call()
		g.next = g.now().Add(g.interval)
		if err == nil {
			g.refusals = 0
			return v, nil
		}
		var f *fetch.Failure
		if !errors.As(err, &f) {
			return nil, err
		}
		switch {
		case f.Kind == fetch.KindThrottled:
			wait, ok := g.coolDown(f.RetryAfter)
			if !ok {
				return nil, err
			}
			g.logf("429 for %s (Retry-After %s); waiting %s, then %s between requests", rawURL, f.RetryAfter, wait, g.interval)
			g.next = g.now().Add(wait)
		case (f.Kind == fetch.KindNetwork || f.Status >= 500) && networkTries < workdayNetworkRetries:
			networkTries++
		default:
			return nil, err
		}
	}
}

// coolDown counts one more 429 and returns how long to wait before asking
// again. ok is false when the gate closed instead.
func (g *workdayGate) coolDown(retryAfter time.Duration) (wait time.Duration, ok bool) {
	g.refusals++
	g.interval = min(2*g.interval, workdayMaxInterval)
	if g.refusals > len(workdayCoolDowns) {
		g.close(fmt.Sprintf("Workday answered 429 %d times in a row", g.refusals))
		return 0, false
	}
	wait = max(workdayCoolDowns[g.refusals-1], retryAfter)
	if wait > workdayMaxCoolDown {
		g.close(fmt.Sprintf("Workday asked for a wait of %s", retryAfter))
		return 0, false
	}
	if g.cooled+wait > workdayCoolDownBudget {
		g.close(fmt.Sprintf("Workday answered 429 again after %s of waiting", g.cooled))
		return 0, false
	}
	g.cooled += wait
	return wait, true
}

func (g *workdayGate) close(why string) {
	g.closed = why
	g.logf("%s; asking Workday nothing more this run", why)
}
