package ats

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/dnexdev/openintern/internal/fetch"
	"github.com/dnexdev/openintern/internal/ingest"
	"github.com/dnexdev/openintern/internal/registry"
	"github.com/dnexdev/openintern/internal/state"
)

// askAgainRun is one ingest of n Workday boards through the real adapter and
// gate, on a synctest clock. answer says whether a tenant answers its ask'th
// time of being asked (from 1), and for how long it then refuses its second
// page. It returns the summary, the run records per company, the times each
// tenant was asked and how long the run took.
func askAgainRun(t *testing.T, n int, slow time.Duration, answer func(tenant, ask int) (bool, time.Duration)) (sum ingest.Summary, runs map[string][]string, asks map[string][]time.Time, took time.Duration) {
	t.Helper()
	const gap = 40 * time.Minute
	var y strings.Builder
	y.WriteString("companies:\n")
	for i := range n {
		fmt.Fprintf(&y, "  - name: t%03[1]d\n    slug: t%03[1]d\n    ats: workday\n    board_token: t%03[1]d|wd1|Careers\n    careers_url: https://t%03[1]d.wd1.myworkdayjobs.com/Careers\n", i)
	}
	reg, err := registry.Load(fstest.MapFS{
		"companies/all.yaml":  {Data: []byte(y.String())},
		"curated/tier-1.yaml": {Data: []byte("slugs:\n  - t000\n")},
		"apply-hosts.tsv":     {Data: []byte("company\thost\tpath_prefix\tadded\tnote\n")},
		"company-aliases.tsv": {Data: []byte("old_slug\tnew_slug\tdate\tnote\n")},
		"job-aliases.tsv":     {Data: []byte("old_job_id\tnew_job_id\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	asks, runs = map[string][]time.Time{}, map[string][]string{}
	synctest.Test(t, func(t *testing.T) {
		// A channel made outside the bubble would stop its clock.
		slots := workdaySlots
		workdaySlots = make(chan struct{}, 1)
		defer func() { workdaySlots = slots }()

		g := newWorkdayGate()
		g.logf = func(string, ...any) {}
		last := map[string]time.Time{}
		pageRefused := map[string]time.Time{}
		stub := &workdayThrottleStub{total: 50, refuse: func(_ int, tenant string, offset int) (bool, string) {
			time.Sleep(slow)
			now := time.Now()
			if at, ok := last[tenant]; !ok || now.Sub(at) > 20*time.Minute {
				asks[tenant] = append(asks[tenant], now)
				delete(pageRefused, tenant)
			}
			last[tenant] = now
			var id int
			fmt.Sscanf(tenant, "t%d", &id)
			ok, wait := answer(id, len(asks[tenant]))
			if !ok || offset == 0 {
				return !ok, ""
			}
			if pageRefused[tenant].IsZero() {
				pageRefused[tenant] = now
			}
			return now.Sub(pageRefused[tenant]) < wait, ""
		}}
		ctx := withWholeWorkdayBoard(withWorkdayGate(fetch.WithRoundTripper(context.Background(), stub), g))
		st := state.New()
		start := time.Now()
		sum, err = ingest.Run(ctx, st, ingest.Options{Fetch: Fetch, Registry: reg,
			AskAgain: &ingest.AskAgainOptions{Times: 2, Gap: gap, Allow: g.askAgain}})
		if err != nil {
			t.Fatal(err)
		}
		took = time.Since(start)
		if stub.overlapped {
			t.Error("two Workday requests were in flight at once")
		}
		for _, r := range st.Runs {
			slug := st.Companies[r.CompanyID].Slug
			runs[slug] = append(runs[slug], r.Status)
		}
	})
	if len(runs) != n || sum.Companies != n || len(sum.Funnel) != n {
		t.Errorf("%d companies with run records, %d in the summary, %d in the funnel; want %d each", len(runs), sum.Companies, len(sum.Funnel), n)
	}
	for slug, r := range runs {
		if len(r) != 1 {
			t.Errorf("%s: run records %v, want one", slug, r)
		}
	}
	for tenant, at := range asks {
		for i := 1; i < len(at); i++ {
			if d := at[i].Sub(at[i-1]); d < gap {
				t.Errorf("%s asked again after %s, want at least %s", tenant, d, gap)
			}
		}
	}
	return sum, runs, asks, took
}

// Boards that refuse are read when a later ask in the same run is answered.
// Of 100 boards here a quarter answer each time; the same run without asking
// again would read 25.
func TestAskAgainReadsBoardsThatAnswerLater(t *testing.T) {
	const n = 100
	first := func(i int) int { return i%4 + 1 } // the ask each board answers
	sum, runs, asks, took := askAgainRun(t, n, 300*time.Millisecond, func(i, ask int) (bool, time.Duration) { return ask >= first(i), 0 })
	for i := range n {
		slug := fmt.Sprintf("t%03d", i)
		want, wantAsks := "ok", first(i)
		if first(i) > 3 {
			want, wantAsks = "error", 3
		}
		if runs[slug][0] != want || len(asks[slug]) != wantAsks {
			t.Errorf("%s: %s after %d asks, want %s after %d", slug, runs[slug][0], len(asks[slug]), want, wantAsks)
		}
	}
	if len(sum.Failures) != 25 || len(sum.AutoDisabled) != 0 {
		t.Errorf("%d failures, auto-disabled %v; want 25 and none", len(sum.Failures), sum.AutoDisabled)
	}
	for _, f := range sum.Failures {
		if !strings.HasPrefix(f.Error, "throttled: ") {
			t.Errorf("%s failed with %q, want throttled", f.Slug, f.Error)
		}
	}
	if took < 80*time.Minute || took > 100*time.Minute {
		t.Errorf("the run took %s, want two gaps of 40 minutes and little more", took)
	}
}

// However Workday answers, a run is done with it soon after the budget. The
// Ingest job is cancelled at 180 minutes, and the apply-link check may take
// 10 of them.
func TestAskAgainRunEndsInTime(t *testing.T) {
	for name, answer := range map[string]func(i, ask int) (bool, time.Duration){
		"no board answers":           func(int, int) (bool, time.Duration) { return false, 0 },
		"every board is interrupted": func(int, int) (bool, time.Duration) { return true, 80 * time.Second },
		"boards never finish":        func(int, int) (bool, time.Duration) { return true, 24 * time.Hour },
		"most refuse, rest slow":     func(i, ask int) (bool, time.Duration) { return (i+ask)%4 == 0, 5 * time.Minute },
	} {
		t.Run(name, func(t *testing.T) {
			_, _, _, took := askAgainRun(t, 100, 5*time.Second, answer)
			t.Logf("took %s", took)
			if limit := workdayRunBudget + workdayMaxCoolDown + time.Minute; took > limit {
				t.Errorf("the run took %s, want at most %s", took, limit)
			}
		})
	}
}
