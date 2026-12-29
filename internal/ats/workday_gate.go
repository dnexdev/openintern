package ats

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/dnexdev/openintern/internal/fetch"
)

// Every Workday request goes through one gate: one request at a time, to
// any tenant, with a pause after each response.
//
// Workday answers 429 per tenant site, not for the client as a whole: in the
// runs of December 2026 one board answered 429 while the next answered
// seconds later, and a board that refused its first request of a run was
// still refusing 7.5 minutes later (run 581). So a 429 is that board's
// answer and the others are still asked:
//
//   - A tenant that answers 429 before it has answered anything is left
//     alone. Its boards fail as throttled after that one request; waiting a
//     few minutes does not help.
//   - A tenant that answers 429 part-way through a board is waited out and
//     the same page is asked for again, so the pages already read are kept.
//     If it keeps refusing, the board fails and the tenant is left alone.
//     Nothing else is asked of Workday during the wait: after a minute's
//     wait 51 of 75 refused pages were answered that way, and 3 of 15 in the
//     one run that kept reading other boards meanwhile (#107, reverted).
//
// A run may ask a tenant it left alone again much later (askAgain). In
// December 2026 a board that had failed was read at the next ask 23% of the
// time a day later, and as often in the one pair of runs 40 minutes apart (11
// of 47).
//
// Failed boards retire nothing (CONTRIBUTING.md). When many tenants in a row
// refuse their first request, the gate closes: it is the client Workday is
// refusing, and the rest of the run asks Workday for nothing more.
const (
	// workdayInterval is the pause between a Workday response and the next
	// Workday request, to any tenant.
	workdayInterval = time.Second
	// After a 429 part-way through a board the pause is this for the rest
	// of the run.
	workdayMaxInterval = 2 * time.Second
	// workdayMaxCoolDown is the longest single wait the gate sits out. A
	// Retry-After beyond it fails the board instead.
	workdayMaxCoolDown = 5 * time.Minute
	// workdayCoolDownBudget is all the waiting on 429s one run may do.
	// Past it, a 429 part-way through a board fails the board at once. At 15
	// minutes the first few boards to be refused used it up, and 84 boards
	// in 14 runs of December 2026 were dropped half-read.
	workdayCoolDownBudget = 45 * time.Minute
	// workdayRefusedInARow closes the gate: this many tenants in a row
	// answered 429 to their first request. The longest streak of throttled
	// boards in the December 2026 runs was 19, on a run where other boards
	// still answered.
	workdayRefusedInARow = 25
	// workdayRefusedAgainInARow is the limit once tenants are asked again.
	// Those have all refused before, so long rows are ordinary: 22 among
	// the boards that had failed one run earlier, in the same runs.
	workdayRefusedAgainInARow = 2 * workdayRefusedInARow
	// workdayRunBudget is how long after its first Workday request a run may
	// keep asking Workday. The Ingest job is cancelled at 180 minutes and
	// would publish nothing; this leaves room for the rest of the run.
	workdayRunBudget = 120 * time.Minute
	// workdayNetworkRetries is how often a request is repeated after a
	// network error or a 5xx.
	workdayNetworkRetries = 2
)

// workdayCoolDowns are the waits after the first, second, ... 429 in a row
// from a tenant that had been answering. A longer Retry-After replaces the
// wait. One more 429 after the last wait fails the board. There is no shorter
// first wait: asked again after 30 s, a tenant refused every time (79 of 79).
var workdayCoolDowns = []time.Duration{90 * time.Second, 2 * time.Minute, 4 * time.Minute}

type workdayGate struct {
	// mu is held for a whole request and for every wait, so Workday sees
	// one request at a time however many boards and details are in flight.
	mu       sync.Mutex
	interval time.Duration
	next     time.Time // no request before this
	started  time.Time // first request of the run
	cooled   time.Duration
	// answered are the tenant hosts that have answered in this run; left
	// are the ones left alone.
	answered map[string]bool
	left     map[string]leftTenant
	refusals map[string]int // 429s in a row from a tenant that had answered
	streak   int            // tenants in a row that refused their first request
	again    bool           // tenants are being asked again
	closed   string         // why the run asks Workday nothing more; "" while open

	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
	logf  func(format string, args ...any)
}

// leftTenant is a tenant the gate asks nothing of.
type leftTenant struct {
	why        string
	since      time.Time
	retryAfter time.Duration // the wait it asked for, if any
}

func newWorkdayGate() *workdayGate {
	return &workdayGate{
		interval: workdayInterval,
		answered: map[string]bool{},
		left:     map[string]leftTenant{},
		refusals: map[string]int{},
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
// single attempt: its quick retries would only repeat a refused request.
func workdayJSON(ctx context.Context, rawURL string, opts fetch.Options) (any, error) {
	opts.Attempts = 1
	return workdayGateFrom(ctx).do(ctx, rawURL, func() (any, error) {
		return getJSON(ctx, rawURL, opts)
	})
}

// workdayTenant is the tenant site a URL belongs to: its host.
func workdayTenant(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		return strings.ToLower(u.Host)
	}
	return rawURL
}

func workdayNotAsked(why, rawURL string) error {
	return fetch.NewFailure(fetch.KindThrottled, why+"; not asked: "+rawURL, 0)
}

func (g *workdayGate) do(ctx context.Context, rawURL string, call func() (any, error)) (any, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	tenant := workdayTenant(rawURL)
	networkTries := 0
	for {
		if g.closed == "" && !g.started.IsZero() && g.now().Sub(g.started) > workdayRunBudget {
			g.close("this run's time for Workday ran out")
		}
		if g.closed != "" {
			return nil, workdayNotAsked(g.closed, rawURL)
		}
		if l, ok := g.left[tenant]; ok {
			return nil, workdayNotAsked(l.why, rawURL)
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
			g.answered[tenant] = true
			g.refusals[tenant] = 0
			g.streak = 0
			return v, nil
		}
		var f *fetch.Failure
		if !errors.As(err, &f) {
			return nil, err
		}
		switch {
		case f.Kind == fetch.KindThrottled && !g.answered[tenant]:
			g.leave(tenant, "answered 429 to its first request", f.RetryAfter)
			g.streak++
			limit := workdayRefusedInARow
			if g.again {
				limit = workdayRefusedAgainInARow
			}
			if g.streak >= limit {
				g.close(fmt.Sprintf("%d Workday tenants in a row answered 429 to their first request", g.streak))
			}
			return nil, err
		case f.Kind == fetch.KindThrottled:
			wait, ok := g.coolDown(tenant, f.RetryAfter)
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

// coolDown counts one more 429 from a tenant that had been answering and
// returns how long to wait before asking it again. ok is false when the
// tenant is left alone instead.
func (g *workdayGate) coolDown(tenant string, retryAfter time.Duration) (wait time.Duration, ok bool) {
	g.refusals[tenant]++
	g.interval = min(2*g.interval, workdayMaxInterval)
	n := g.refusals[tenant]
	if n > len(workdayCoolDowns) {
		g.leave(tenant, fmt.Sprintf("answered 429 %d times in a row", n), retryAfter)
		return 0, false
	}
	wait = max(workdayCoolDowns[n-1], retryAfter)
	if wait > workdayMaxCoolDown {
		g.leave(tenant, fmt.Sprintf("asked for a wait of %s", retryAfter), retryAfter)
		return 0, false
	}
	if g.cooled+wait > workdayCoolDownBudget {
		g.leave(tenant, fmt.Sprintf("answered 429 after this run had waited %s on Workday", g.cooled), retryAfter)
		return 0, false
	}
	g.cooled += wait
	return wait, true
}

// leave stops asking one tenant, for the rest of the run unless askAgain
// lets it back in.
func (g *workdayGate) leave(tenant, why string, retryAfter time.Duration) {
	g.left[tenant] = leftTenant{tenant + " " + why, g.now(), retryAfter}
	g.logf("%s %s (Retry-After %s); leaving it alone", tenant, why, retryAfter)
}

// askAgain reports whether the run may still ask Workday at the time at. If
// so, the tenants that will have been left alone for gap by then may be asked
// again as if for the first time: one more 429 and they are left alone again.
// One whose Retry-After was longer than gap is not asked again. A closed gate
// stays closed, and the budgets go on counting.
func (g *workdayGate) askAgain(at time.Time, gap time.Duration) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed != "" || (!g.started.IsZero() && at.Sub(g.started) > workdayRunBudget) {
		return false
	}
	g.again = true
	for tenant, l := range g.left {
		if l.retryAfter <= gap && at.Sub(l.since) >= gap {
			delete(g.left, tenant)
			delete(g.answered, tenant)
			delete(g.refusals, tenant)
		}
	}
	return true
}

// WorkdayAskAgain is askAgain for this process's ingest run.
func WorkdayAskAgain(at time.Time, gap time.Duration) bool { return workdayRunGate.askAgain(at, gap) }

func (g *workdayGate) close(why string) {
	g.closed = why
	g.logf("%s; asking Workday nothing more this run", why)
}
