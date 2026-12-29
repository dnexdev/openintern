package ingest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/dnexdev/openintern/internal/fetch"
	"github.com/dnexdev/openintern/internal/model"
	"github.com/dnexdev/openintern/internal/registry"
	"github.com/dnexdev/openintern/internal/state"
)

func askAgainRegistry(t *testing.T, companies map[string]string) *registry.Registry {
	t.Helper()
	y := "companies:\n"
	for slug, ats := range companies {
		token := slug
		if ats == "workday" {
			token += "|wd1|Careers"
		}
		y += fmt.Sprintf("  - name: %[1]s\n    slug: %[1]s\n    ats: %[2]s\n    board_token: %[3]s\n    careers_url: https://%[1]s.example/careers\n", slug, ats, token)
	}
	reg, err := registry.Load(fstest.MapFS{
		registry.CompaniesDir + "/test.yaml": {Data: []byte(y)},
		registry.Tier1Path:                   {Data: []byte("slugs:\n  - later\n")},
		registry.ApplyHostsPath:              {Data: nil},
		registry.CompanyAliasesPath:          {Data: nil},
		registry.JobAliasesPath:              {Data: nil},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// Only throttled Workday companies are asked again, each at least the gap
// after its last ask, and only the last answer is recorded.
func TestAskAgain(t *testing.T) {
	const gap = 40 * time.Minute
	throttled := fetch.NewFailure(fetch.KindThrottled, "HTTP 429 for https://x.example", 429)
	long := fetch.NewFailure(fetch.KindThrottled, "HTTP 429 for https://x.example", 429)
	long.RetryAfter = time.Hour
	notFound := fetch.NewFailure(fetch.KindNotFound, "HTTP 404 for https://x.example", 404)
	reg := askAgainRegistry(t, map[string]string{"fine": "workday", "later": "workday", "never": "workday",
		"moved": "workday", "gone": "workday", "long": "workday", "other": "greenhouse"})
	// What each company's asks get, the last one repeated; nil is an answer.
	answers := map[string][]error{
		"fine": {nil}, "later": {throttled, throttled, nil}, "never": {throttled},
		"moved": {throttled, notFound}, "gone": {notFound}, "long": {long}, "other": {throttled},
	}
	for _, tc := range []struct {
		name     string
		off      bool
		allow    func(asked int) bool // the asked'th question of Allow, from 1
		wantAsks map[string]int
		wantOK   string
		// wantAllowed is how often Allow is asked: once per chunk of a
		// round, and never again once it said no.
		wantAllowed int
	}{
		{name: "on", allow: func(int) bool { return true }, wantOK: "fine later", wantAllowed: 2,
			wantAsks: map[string]int{"fine": 1, "later": 3, "never": 3, "moved": 2, "gone": 1, "long": 1, "other": 1}},
		{name: "off", off: true, wantOK: "fine",
			wantAsks: map[string]int{"fine": 1, "later": 1, "never": 1, "moved": 1, "gone": 1, "long": 1, "other": 1}},
		{name: "Workday closed at once", allow: func(int) bool { return false }, wantOK: "fine", wantAllowed: 1,
			wantAsks: map[string]int{"fine": 1, "later": 1, "never": 1, "moved": 1, "gone": 1, "long": 1, "other": 1}},
		{name: "Workday closed after one more ask", allow: func(asked int) bool { return asked == 1 }, wantOK: "fine", wantAllowed: 2,
			wantAsks: map[string]int{"fine": 1, "later": 2, "never": 2, "moved": 2, "gone": 1, "long": 1, "other": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				asks := map[string][]time.Time{}
				fetcher := func(_ context.Context, _, token string) ([]model.NormalizedJob, error) {
					slug, _, _ := strings.Cut(token, "|")
					time.Sleep(time.Second)
					mu.Lock()
					defer mu.Unlock()
					asks[slug] = append(asks[slug], time.Now())
					a := answers[slug]
					if err := a[min(len(asks[slug]), len(a))-1]; err != nil {
						return nil, err
					}
					return []model.NormalizedJob{{ExternalID: "1", Title: "Software Engineer Intern (Summer 2027)",
						ApplyURL: "https://" + slug + ".wd1.myworkdayjobs.com/Careers/job/1", Description: "Software engineering internship, React."}}, nil
				}
				st := state.New()
				opts := Options{Fetch: fetcher, Registry: reg}
				allowed := 0
				if !tc.off {
					opts.AskAgain = &AskAgainOptions{Times: 2, Gap: gap, Allow: func(at time.Time, g time.Duration) bool {
						if allowed++; g != gap || at.Before(time.Now()) {
							t.Errorf("asked about %s from now with gap %s", time.Until(at), g)
						}
						return tc.allow(allowed)
					}}
				}
				sum, err := Run(context.Background(), st, opts)
				if err != nil {
					t.Fatal(err)
				}
				var ok []string
				records := map[string]int{}
				for _, r := range st.Runs {
					slug := st.Companies[r.CompanyID].Slug
					records[slug]++
					if r.Status == "ok" {
						ok = append(ok, slug)
					}
				}
				if got := strings.Join(ok, " "); got != tc.wantOK || allowed != tc.wantAllowed {
					t.Errorf("read %q after asking Allow %d times, want %q and %d", got, allowed, tc.wantOK, tc.wantAllowed)
				}
				if sum.Companies != len(answers) || len(sum.Failures) != len(answers)-len(ok) {
					t.Errorf("summary has %d companies and %d failures, want %d and %d", sum.Companies, len(sum.Failures), len(answers), len(answers)-len(ok))
				}
				for slug, want := range tc.wantAsks {
					at := asks[slug]
					if len(at) != want || records[slug] != 1 {
						t.Errorf("%s: asked %d times, %d run records; want %d and 1", slug, len(at), records[slug], want)
					}
					for i := 1; i < len(at); i++ {
						if d := at[i].Sub(at[i-1]); d < gap {
							t.Errorf("%s asked again after %s, want at least %s", slug, d, gap)
						}
					}
				}
			})
		})
	}
}

// A cancelled run does not sit out the gap.
func TestAskAgainStopsWhenCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		start := time.Now()
		_, err := Run(ctx, state.New(), Options{
			Registry: askAgainRegistry(t, map[string]string{"later": "workday"}),
			Fetch: func(context.Context, string, string) ([]model.NormalizedJob, error) {
				return nil, fetch.NewFailure(fetch.KindThrottled, "HTTP 429", 429)
			},
			AskAgain: &AskAgainOptions{Times: 2, Gap: 40 * time.Minute, Allow: func(time.Time, time.Duration) bool { return true }},
		})
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Minute {
			t.Fatalf("%v after %s, want the deadline after a minute", err, time.Since(start))
		}
	})
}
