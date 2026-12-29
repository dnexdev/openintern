package ats

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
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
//   - A tenant that answers 429 before it has answered anything in this run
//     is left alone for the rest of the run. Its boards fail as throttled
//     after that one request; waiting does not help.
//   - A tenant that answers 429 part-way through a board is waited out and
//     the same page is asked for again, so the pages already read are kept.
//     If it keeps refusing, the board fails and the tenant is left alone.
//     Only that tenant waits; the others are asked in the meantime. When
//     every wait stopped the whole gate and came out of one budget, boards
//     early in the alphabet spent it and 84 boards in 14 runs of December
//     2026 were dropped half-read, though a tenant that was waited out
//     nearly always answered again.
//
// Failed boards retire nothing (CONTRIBUTING.md). When many tenants in a row
// refuse their first request, the gate closes: it is the client Workday is
// refusing, and the rest of the run asks Workday for nothing more.
const (
	// workdayInterval is the pause between a Workday response and the next
	// Workday request, to any tenant.
	workdayInterval = time.Second
	// After a 429 part-way through a board the pause between requests, to
	// any tenant, is this for the rest of the run.
	workdayMaxInterval = 2 * time.Second
	// workdayMaxCoolDown is the longest single wait for a tenant. A
	// Retry-After beyond it fails the board instead.
	workdayMaxCoolDown = 5 * time.Minute
	// workdayCoolDownBudget is all the waiting on 429s one run may do for
	// one tenant. Past it, the tenant's next 429 fails the board at once.
	workdayCoolDownBudget = 15 * time.Minute
	// workdayRefusedInARow closes the gate: this many tenants in a row
	// answered 429 to their first request. The longest streak of throttled
	// boards in the December 2026 runs was 19, on a run where other boards
	// still answered.
	workdayRefusedInARow = 25
	// workdayRunBudget is how long after its first Workday request a run may
	// keep asking Workday. The Ingest job is cancelled at 180 minutes and
	// would publish nothing; this leaves room for the other boards.
	workdayRunBudget = 100 * time.Minute
	// workdayNetworkRetries is how often a request is repeated after a
	// network error or a 5xx.
	workdayNetworkRetries = 2
)

// workdayCoolDowns are the waits after the first, second, ... 429 in a row
// from a tenant that had been answering. A longer Retry-After replaces the
// wait. One more 429 after the last wait fails the board.
var workdayCoolDowns = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute}

type workdayGate struct {
	// turn holds a value for a whole request and for the pause before it,
	// so Workday sees one request at a time however many boards are in
	// flight. It is free while a tenant waits out a 429. It guards the
	// fields below; a channel, so a cancelled run stops queueing for it.
	turn     chan struct{}
	interval time.Duration
	next     time.Time // no request before this
	started  time.Time // first request of the run
	// ready is when a tenant that answered 429 may be asked again; cooled
	// is all the waiting done for it.
	ready  map[string]time.Time
	cooled map[string]time.Duration
	// answered are the tenant hosts that have answered in this run; left
	// are the ones left alone for the rest of it, with the reason.
	answered map[string]bool
	left     map[string]string
	refusals map[string]int // 429s in a row from a tenant that had answered
	streak   int            // tenants in a row that refused their first request
	closed   string         // why the run asks Workday nothing more; "" while open

	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
	logf  func(format string, args ...any)
}

func newWorkdayGate() *workdayGate {
	return &workdayGate{
		turn:     make(chan struct{}, 1),
		interval: workdayInterval,
		ready:    map[string]time.Time{},
		cooled:   map[string]time.Duration{},
		answered: map[string]bool{},
		left:     map[string]string{},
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
	tenant := workdayTenant(rawURL)
	networkTries := 0
	for {
		wait, v, err := g.ask(ctx, tenant, rawURL, &networkTries, call)
		if wait <= 0 {
			return v, err
		}
		if err := g.sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// ask sends one request when its turn comes, and again after a network
// error. A wait above zero means nothing is decided yet: the tenant is
// waiting out a 429, and the caller asks again after that long.
func (g *workdayGate) ask(ctx context.Context, tenant, rawURL string, networkTries *int, call func() (any, error)) (wait time.Duration, v any, err error) {
	select {
	case g.turn <- struct{}{}:
		defer func() { <-g.turn }()
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	}
	for {
		if g.closed == "" && !g.started.IsZero() && g.now().Sub(g.started) > workdayRunBudget {
			g.close("this run's time for Workday ran out")
		}
		if g.closed != "" {
			return 0, nil, workdayNotAsked(g.closed, rawURL)
		}
		if why := g.left[tenant]; why != "" {
			return 0, nil, workdayNotAsked(why, rawURL)
		}
		if d := g.ready[tenant].Sub(g.now()); d > 0 {
			return d, nil, nil
		}
		if d := g.next.Sub(g.now()); d > 0 {
			if err := g.sleep(ctx, d); err != nil {
				return 0, nil, err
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
			return 0, v, nil
		}
		var f *fetch.Failure
		if !errors.As(err, &f) {
			return 0, nil, err
		}
		switch {
		case f.Kind == fetch.KindThrottled && !g.answered[tenant]:
			g.leave(tenant, "answered 429 to its first request of this run", f.RetryAfter)
			g.streak++
			if g.streak >= workdayRefusedInARow {
				g.close(fmt.Sprintf("%d Workday tenants in a row answered 429 to their first request", g.streak))
			}
			return 0, nil, err
		case f.Kind == fetch.KindThrottled:
			wait, ok := g.coolDown(tenant, f.RetryAfter)
			if !ok {
				return 0, nil, err
			}
			g.logf("429 for %s (Retry-After %s); asking it again in %s, others meanwhile, %s between requests", rawURL, f.RetryAfter, wait, g.interval)
			g.next = g.now().Add(g.interval)
			g.ready[tenant] = g.now().Add(wait)
		case (f.Kind == fetch.KindNetwork || f.Status >= 500) && *networkTries < workdayNetworkRetries:
			*networkTries++
		default:
			return 0, nil, err
		}
	}
}

// coolDown counts one more 429 from a tenant that had been answering and
// returns how long to wait before asking it again. ok is false when the
// tenant is left alone for the rest of the run instead.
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
	if g.cooled[tenant]+wait > workdayCoolDownBudget {
		g.leave(tenant, fmt.Sprintf("answered 429 after this run had waited %s for it", g.cooled[tenant]), retryAfter)
		return 0, false
	}
	g.cooled[tenant] += wait
	return wait, true
}

// leave stops asking one tenant for the rest of the run.
func (g *workdayGate) leave(tenant, why string, retryAfter time.Duration) {
	g.left[tenant] = tenant + " " + why
	g.logf("%s %s (Retry-After %s); not asking it again this run", tenant, why, retryAfter)
}

func (g *workdayGate) close(why string) {
	g.closed = why
	g.logf("%s; asking Workday nothing more this run", why)
}
