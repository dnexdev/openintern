package ingest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/dnexdev/openintern/internal/fetch"
	"github.com/dnexdev/openintern/internal/state"
)

// AskAgainOptions configures asking throttled Workday companies again later
// in the same run. Workday refuses most boards at any one ask, and which ones
// changes from ask to ask: three full runs in a row in December 2026 read 8
// to 17 of 100 boards each, and 30 to 34 between them.
//
// A company asked again has not failed yet: only its last answer is applied
// and recorded, so a run still counts once toward auto-disable and the
// empty-run rule, and still retires nothing for a board it could not read.
type AskAgainOptions struct {
	// Times is how many more times a company may be asked.
	Times int
	// Gap is the least time between two asks of the same company.
	Gap time.Duration
	// Allow reports whether Workday may be asked at the given time, and
	// lifts what was held against companies left alone for gap by then
	// (ats.WorkdayAskAgain).
	Allow func(at time.Time, gap time.Duration) bool
}

// askAgain is the bookkeeping of one run; its zero options ask once.
type askAgain struct {
	opts AskAgainOptions
	log  io.Writer
	runs int                  // rounds started after the first
	size int                  // companies in this round; 0 once it is logged
	due  map[string]time.Time // company id: not before this
	last map[string]fetched   // company id: its latest answer
}

func newAskAgain(opts *AskAgainOptions, log io.Writer) *askAgain {
	a := &askAgain{log: log, due: map[string]time.Time{}, last: map[string]fetched{}}
	if opts != nil {
		a.opts = *opts
	}
	return a
}

// later reports whether the company is to be asked again instead of having
// this answer applied. One that asked for a longer wait than the gap is not.
func (a *askAgain) later(c *state.Company, res fetched) bool {
	var f *fetch.Failure
	if a.runs >= a.opts.Times || c.ATS != "workday" || !errors.As(res.err, &f) || f.Kind != fetch.KindThrottled || f.RetryAfter > a.opts.Gap {
		return false
	}
	a.due[c.ID] = time.Now().Add(a.opts.Gap)
	a.last[c.ID] = res
	return true
}

func (a *askAgain) startRound(companies int) {
	a.runs++
	a.size = companies
}

// logRound writes one line for the round, when its first chunk is settled.
func (a *askAgain) logRound(what string) {
	if a.log != nil && a.size > 0 {
		companyLogMu.Lock()
		defer companyLogMu.Unlock()
		fmt.Fprintf(a.log, "[ingest] %d throttled Workday companies: %s (%d of %d)\n", a.size, what, a.runs, a.opts.Times)
	}
	a.size = 0
}

// wait returns when every company of the chunk may be asked. It returns
// false at once when Workday may not be asked at that time any more; the
// companies' latest answers then stand.
func (a *askAgain) wait(ctx context.Context, chunk []*state.Company) (bool, error) {
	var at time.Time
	for _, c := range chunk {
		if due := a.due[c.ID]; due.After(at) {
			at = due
		}
	}
	if at.IsZero() {
		return true, nil // the first round
	}
	if now := time.Now(); at.Before(now) {
		at = now
	}
	if !a.opts.Allow(at, a.opts.Gap) {
		a.logRound("not asking again, this run is done with Workday")
		return false, nil
	}
	a.logRound("asking again from " + at.UTC().Format("15:04:05"))
	t := time.NewTimer(time.Until(at))
	defer t.Stop()
	select {
	case <-t.C:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}
