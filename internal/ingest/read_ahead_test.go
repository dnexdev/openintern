package ingest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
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

// aheadRegistry has 60 companies whose slugs alternate between two sources
// and Workday: c00-a, c00-g, c00-w, c01-a, ...
func aheadRegistry(t *testing.T) *registry.Registry {
	t.Helper()
	var b strings.Builder
	b.WriteString("companies:\n")
	for i := range 20 {
		for _, s := range []struct{ prefix, ats, token string }{
			{"c%02d-g", "greenhouse", "g%02d"}, {"c%02d-w", "workday", "w%02d|wd1|Careers"}, {"c%02d-a", "ashby", "a%02d"},
		} {
			slug := fmt.Sprintf(s.prefix, i)
			fmt.Fprintf(&b, "  - name: %s\n    slug: %s\n    ats: %s\n    board_token: %s\n    careers_url: https://%s.example/careers\n    website_url: https://%s.example\n    active: true\n",
				slug, slug, s.ats, fmt.Sprintf(s.token, i), slug, slug)
		}
	}
	reg, err := registry.Load(fstest.MapFS{
		registry.CompaniesDir + "/test.yaml": {Data: []byte(b.String())},
		registry.Tier1Path:                   {Data: []byte("slugs:\n  - c00-g\n")},
		registry.ApplyHostsPath:              {Data: nil},
		registry.CompanyAliasesPath:          {Data: nil},
		registry.JobAliasesPath:              {Data: nil},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// aheadBoards lists one internship per board. A Workday board takes as long
// as slow says; the others take a second.
type aheadBoards struct {
	mu      sync.Mutex
	slow    func(token string) time.Duration
	fail    func(token string) error
	started []string // Workday boards, in the order they were asked for
	open    int      // Workday boards being read now
	most    int
}

func (b *aheadBoards) fetch(ctx context.Context, ats, token string) ([]model.NormalizedJob, error) {
	d := time.Second
	if ats == "workday" {
		d = b.slow(token)
		b.mu.Lock()
		b.started = append(b.started, token)
		b.open++
		b.most = max(b.most, b.open)
		b.mu.Unlock()
		defer func() {
			b.mu.Lock()
			b.open--
			b.mu.Unlock()
		}()
	}
	select {
	case <-time.After(d):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if b.fail != nil {
		if err := b.fail(token); err != nil {
			return nil, err
		}
	}
	name, _, _ := strings.Cut(token, "|")
	return []model.NormalizedJob{{ExternalID: "1", Title: "Software Engineer Intern (Summer 2027)",
		ApplyURL: "https://" + name + ".example/jobs/1", Description: "Software engineering internship, React."}}, nil
}

// aheadRun is one ingest from an empty state with counted ids; it returns
// the state files and the summary.
func aheadRun(t *testing.T, reg *registry.Registry, b *aheadBoards) (map[string]string, Summary) {
	t.Helper()
	n := 0
	st := state.New()
	sum, err := Run(t.Context(), st, Options{Fetch: b.fetch, Registry: reg, Now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC),
		NewID: func() string { n++; return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }})
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for name, raw := range state.Encode(st) {
		files[name] = string(raw)
	}
	return files, sum
}

// Which Workday board is finished first does not reach the state or the
// summary, failed and panicking boards included.
func TestReadAheadOrderDoesNotReachTheState(t *testing.T) {
	reg := aheadRegistry(t)
	fail := func(token string) error {
		switch token {
		case "w03|wd1|Careers":
			return fetch.NewFailure(fetch.KindThrottled, "HTTP 429", 429)
		case "w07|wd1|Careers":
			panic("boom")
		}
		return nil
	}
	var files []map[string]string
	var sums []Summary
	for _, slow := range []func(string) time.Duration{
		func(string) time.Duration { return time.Second },
		func(token string) time.Duration { // the first boards take longest
			i := int(token[1]-'0')*10 + int(token[2]-'0')
			return time.Duration(20-i) * time.Minute
		},
	} {
		synctest.Test(t, func(t *testing.T) {
			f, sum := aheadRun(t, reg, &aheadBoards{slow: slow, fail: fail})
			files, sums = append(files, f), append(sums, sum)
		})
	}
	if !reflect.DeepEqual(files[0], files[1]) {
		t.Error("the state depends on the order in which Workday boards finished")
	}
	if !reflect.DeepEqual(sums[0], sums[1]) {
		t.Errorf("summaries differ:\n%+v\n%+v", sums[0], sums[1])
	}
	if len(sums[0].Failures) != 2 || sums[0].Failures[1].Error != "boom" || sums[0].JobsUpserted != 58 {
		t.Errorf("failures %v, %d upserts; want the 429 and the panic, and 58 upserts", sums[0].Failures, sums[0].JobsUpserted)
	}
}

// Slow Workday boards are read side by side, in order and never more than
// WorkdayConcurrency at once: 20 boards of 3 minutes take 9, not 60.
func TestReadAheadReadsWorkdaySideBySide(t *testing.T) {
	reg := aheadRegistry(t)
	synctest.Test(t, func(t *testing.T) {
		b := &aheadBoards{slow: func(string) time.Duration { return 3 * time.Minute }}
		start := time.Now()
		_, sum := aheadRun(t, reg, b)
		if sum.JobsUpserted != 60 {
			t.Errorf("%d upserts, want 60", sum.JobsUpserted)
		}
		if took := time.Since(start); took > 10*time.Minute {
			t.Errorf("took %s, want the Workday boards read side by side", took)
		}
		if b.most != WorkdayConcurrency {
			t.Errorf("%d Workday boards at once, want %d", b.most, WorkdayConcurrency)
		}
		if len(b.started) != 20 {
			t.Errorf("%d Workday reads, want each board once", len(b.started))
		}
		for i, token := range b.started {
			// Boards that start together may swap places, no more than that.
			if n := int(token[1]-'0')*10 + int(token[2]-'0'); n/WorkdayConcurrency != i/WorkdayConcurrency {
				t.Errorf("read %d was %s: the queue is out of order", i, token)
			}
		}
	})
}

// A run that ends early ends the reads it started.
func TestReadAheadStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var companies []*state.Company
		for i := range 20 {
			companies = append(companies, &state.Company{Company: model.Company{ID: fmt.Sprint(i), ATS: "workday"}})
		}
		companies = append(companies, &state.Company{Company: model.Company{ID: "other", ATS: "lever"}})
		var mu sync.Mutex
		reads := 0
		ahead, stop := readAhead(t.Context(), companies,
			func(*state.Company) *model.KnownPostings { return model.NewKnownPostings(nil) },
			func(ctx context.Context, _ *state.Company, _ *model.KnownPostings) fetched {
				mu.Lock()
				reads++
				mu.Unlock()
				<-ctx.Done()
				return fetched{err: ctx.Err()}
			})
		if len(ahead) != 20 || ahead["other"] != nil {
			t.Fatalf("%d companies read ahead, want the 20 on Workday", len(ahead))
		}
		synctest.Wait()
		stop()
		if reads != WorkdayConcurrency {
			t.Errorf("%d reads, want none started after the stop", reads)
		}
		for id, a := range ahead {
			<-a.done
			if !errors.Is(a.res.err, context.Canceled) {
				t.Errorf("company %s: %v, want cancelled", id, a.res.err)
			}
		}
	})
}
