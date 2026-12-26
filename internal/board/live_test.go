package board

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dnexdev/openintern/internal/model"
	"github.com/dnexdev/openintern/internal/proven"
	"github.com/dnexdev/openintern/internal/registry"
)

// liveWorld is everything a store reads from outside: the dump, the kill
// switch and the clock, all changeable under a running store.
type liveWorld struct {
	mu   sync.Mutex
	dump []byte
	kill []byte
	ms   atomic.Int64
}

func (w *liveWorld) RoundTrip(r *http.Request) (*http.Response, error) {
	w.mu.Lock()
	body, status := []byte(nil), http.StatusNotFound
	switch path.Base(r.URL.Path) {
	case "jobs.json":
		body, status = w.dump, http.StatusOK
	case "kill.json":
		body, status = w.kill, http.StatusOK
	}
	w.mu.Unlock()
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
}

func (w *liveWorld) set(dump *model.JobsDump, kill string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if dump != nil {
		w.dump, _ = json.Marshal(dump)
	}
	w.kill = []byte(kill)
}

func (w *liveWorld) at(t time.Time) { w.ms.Store(t.UnixMilli()) }

// store reads the kill switch again whenever the clock has moved.
func (w *liveWorld) store() *Store {
	return NewStore(Options{
		DumpSource:       "http://state.invalid/jobs.json",
		KillSwitchSource: "http://state.invalid/kill.json",
		HTTPClient:       &http.Client{Transport: w},
		Now:              func() time.Time { return time.UnixMilli(w.ms.Load()).UTC() },
		KillRefresh:      time.Nanosecond,
	})
}

// The request path as it was before the public set was shared: every call
// filters the whole dump, sorts the matches and groups them again.

func referenceLiveJobs(s *Store, ctx context.Context) ([]model.DumpJob, *model.JobsDump, error) {
	ks, err := s.RefreshKillSwitch(ctx)
	if err != nil {
		return nil, nil, err
	}
	dump, err := s.jobsDump(ctx)
	if err != nil {
		return nil, nil, err
	}
	now := s.now()
	jobs := make([]model.DumpJob, 0, len(dump.Jobs))
	for _, job := range dump.Jobs {
		if s.publishable(job, ks, s.applyURLAllowed) && s.isPublic(job, now) {
			jobs = append(jobs, job)
		}
	}
	return jobs, dump, nil
}

func referenceFilterJobs(jobs []model.DumpJob, opts FamilyQuery) []model.DumpJob {
	filtered := matchJobs(jobs, opts)
	sort.SliceStable(filtered, func(i, j int) bool {
		return sortTimestamp(filtered[i], opts.Sort).After(sortTimestamp(filtered[j], opts.Sort))
	})
	return filtered
}

func referenceQuery(s *Store, ctx context.Context, opts FamilyQuery) (FamilyPage, error) {
	jobs, dump, err := referenceLiveJobs(s, ctx)
	if err != nil {
		return FamilyPage{}, err
	}
	if opts.Sort != SortPosted && opts.Sort != SortPrestige {
		opts.Sort = SortFirstSeen
	}
	if opts.Limit < 0 {
		opts.Limit = 0
	}
	if opts.Offset < 0 {
		opts.Offset = 0
	}
	families := orderFamilies(familiesFromJobs(referenceFilterJobs(jobs, opts), opts), opts.Sort)
	total := len(families)
	start := min(opts.Offset, total)
	end := min(start+opts.Limit, total)
	page := make([]JobFamily, 0, end-start)
	for _, family := range families[start:end] {
		page = append(page, JobFamily{
			RoleFamilyID:   family.roleFamilyID,
			Title:          displayTitle(family.titles, family.normalizedTitle),
			Company:        family.company,
			Roles:          nonNilStrings(family.roles),
			Regions:        nonNilStrings(family.regions),
			Terms:          nonNilStrings(family.terms),
			DurationMonths: nonNilInts(family.durationMonths),
			Excerpt:        family.excerpt,
			Source:         family.source,
			FirstSeenAt:    isoMilliseconds(family.sortTime),
			Postings:       append([]JobPosting(nil), family.postings...),
		})
	}
	return FamilyPage{Families: page, Total: total, DataSource: dataSource(dump)}, nil
}

func referenceCompanyOptions(s *Store, ctx context.Context) ([]CompanyOption, DataSource, error) {
	jobs, dump, err := referenceLiveJobs(s, ctx)
	if err != nil {
		return nil, DataSource{}, err
	}
	bySlug := make(map[string]string)
	for _, job := range jobs {
		bySlug[job.Company.Slug] = job.Company.Name
	}
	options := make([]CompanyOption, 0, len(bySlug))
	for slug, name := range bySlug {
		options = append(options, CompanyOption{Slug: slug, Name: name})
	}
	sort.SliceStable(options, func(i, j int) bool { return compareCompanyName(options[i].Name, options[j].Name) })
	return options, dataSource(dump), nil
}

func referenceCounts(s *Store, ctx context.Context) (CorpusStats, DumpStatus, error) {
	jobs, dump, err := referenceLiveJobs(s, ctx)
	if err != nil {
		return CorpusStats{}, DumpStatus{}, err
	}
	slugs := make(map[string]struct{})
	for _, job := range jobs {
		slugs[job.Company.Slug] = struct{}{}
	}
	generatedAt := dump.GeneratedAt
	return CorpusStats{ActiveCompanies: len(slugs), LastIngest: &generatedAt, DataSource: dataSource(dump)},
		DumpStatus{GeneratedAt: dump.GeneratedAt, ActiveJobs: len(jobs), ActiveCompanies: len(slugs)}, nil
}

// Random worlds.

var liveBase = time.Date(2026, time.December, 25, 12, 0, 0, 0, time.UTC)

var liveCompanies = []struct{ slug, name, url string }{
	{"stripe", "Stripe", "https://stripe.com/jobs/listing/"},
	{"cloudflare", "Cloudflare", "https://boards.greenhouse.io/cloudflare/jobs/"},
	{"figma", "Figma", "https://boards.greenhouse.io/figma/jobs/"},
	{"notion", "notion", "https://jobs.ashbyhq.com/notion/"},
	{"databricks", "Databricks", "https://databricks.com/company/careers/"},
	{"acme-test", "Acme", "https://jobs.acme.example/"},
}

var liveWords = []string{"Software", "Engineer", "Intern", "Data", "Research", "Co-op", "Platform", "ML"}

func pick[T any](rng *rand.Rand, from []T) T { return from[rng.Intn(len(from))] }

func subset[T any](rng *rand.Rand, from []T, chance float64) []T {
	out := []T{}
	for _, v := range from {
		if rng.Float64() < chance {
			out = append(out, v)
		}
	}
	return out
}

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func randomJob(rng *rand.Rand, n int) model.DumpJob {
	company := pick(rng, liveCompanies)
	// A small pool of instants, so many jobs tie in every sort.
	instant := func() string {
		if rng.Intn(30) == 0 {
			return "not a time"
		}
		return stamp(liveBase.Add(-time.Duration(rng.Intn(40)) * 5 * 24 * time.Hour))
	}
	job := model.DumpJob{
		ID:          fmt.Sprintf("%08x-0000-4000-8000-%012x", rng.Uint32(), n),
		Title:       pick(rng, liveWords) + " " + pick(rng, liveWords),
		Company:     model.DumpCompanyRef{Name: company.name, Slug: company.slug, ATS: "greenhouse"},
		Locations:   subset(rng, []string{"Toronto", "San Francisco", " ", "Remote"}, 0.4),
		ApplyURL:    company.url + fmt.Sprint(n),
		Terms:       subset(rng, TermOptions, 0.3),
		Roles:       subset(rng, RoleOptions, 0.15),
		Regions:     subset(rng, RegionOptions, 0.3),
		IsRemote:    rng.Intn(4) == 0,
		Source:      "greenhouse",
		FirstSeenAt: instant(),
		LastSeenAt:  stamp(liveBase),
	}
	job.DurationMonths = subset(rng, DurationOptions, 0.3)
	switch rng.Intn(12) {
	case 0:
		job.ApplyURL = "https://evil.example/apply/" + fmt.Sprint(n%3)
	case 1:
		job.ApplyURL = "not a url"
	}
	if rng.Intn(3) > 0 {
		posted := instant()
		job.PostedAt = &posted
	}
	if rng.Intn(2) == 0 {
		for range 1 + rng.Intn(3) {
			year := 2026 + rng.Intn(3)
			if rng.Intn(40) == 0 {
				year = pick(rng, []int{-5, 400000})
			}
			job.TermYears = append(job.TermYears, model.TermYear{Term: pick(rng, []string{"summer", "fall", "winter", "spring", "other"}), Year: year})
		}
	}
	if rng.Intn(3) == 0 {
		excerpt := "About the role " + fmt.Sprint(n)
		job.Excerpt = &excerpt
	}
	switch rng.Intn(4) {
	case 0, 1:
		job.RoleFamilyID = fmt.Sprintf("family-%s-%d", company.slug, rng.Intn(4))
		job.NormalizedTitle = "Normalized " + job.RoleFamilyID
	case 2:
		job.RoleFamilyID = "family-" + job.ID
	}
	return job
}

func randomDump(rng *rand.Rand) *model.JobsDump {
	dump := &model.JobsDump{GeneratedAt: stamp(liveBase.Add(-time.Duration(rng.Intn(1000)) * time.Minute)), Jobs: []model.DumpJob{}}
	for n := range 20 + rng.Intn(50) {
		dump.Jobs = append(dump.Jobs, randomJob(rng, n))
	}
	dump.Count = len(dump.Jobs)
	return dump
}

func randomKill(rng *rand.Rand, dump *model.JobsDump) string {
	// Empty lists, not null: the parser refuses null for a list.
	jobs, companies, hosts := []string{}, []string{}, []string{}
	for _, job := range dump.Jobs {
		if rng.Intn(8) == 0 {
			jobs = append(jobs, strings.ToUpper(job.ID))
		}
	}
	if rng.Intn(3) == 0 {
		companies = append(companies, pick(rng, liveCompanies).slug)
	}
	if rng.Intn(4) == 0 {
		hosts = append(hosts, pick(rng, []string{"evil.example", "stripe.com", "boards.greenhouse.io"}))
	}
	body, _ := json.Marshal(map[string]any{"jobs": jobs, "companies": companies, "hosts": hosts})
	return string(body)
}

// randomClock favours the instants where an answer changes: one millisecond
// either side of a job's deadline.
func randomClock(rng *rand.Rand, dump *model.JobsDump, now time.Time) time.Time {
	switch rng.Intn(10) {
	case 0:
		return liveBase.Add(time.Duration(rng.Intn(800)-400) * 24 * time.Hour)
	case 1, 2, 3:
		if end, ok := freshUntil(pick(rng, dump.Jobs)); ok && end > 0 && end < proven.NatLimit {
			return time.UnixMilli(end + int64(rng.Intn(3)) - 1)
		}
	case 4:
		return now.Add(-time.Duration(rng.Intn(5000)) * time.Millisecond)
	case 5:
		return time.Time{} // before 1970: outside the freshness rule's range
	}
	return now.Add(time.Duration(rng.Intn(5000)) * time.Millisecond)
}

func randomQuery(rng *rand.Rand, dump *model.JobsDump) FamilyQuery {
	q := FamilyQuery{
		Sort:   pick(rng, []FamilySort{"", SortFirstSeen, SortPosted, SortPrestige, "bogus"}),
		Limit:  pick(rng, []int{-1, 0, 1, 5, 27, 100}),
		Offset: pick(rng, []int{-3, 0, 0, 1, 5, 40, 1000}),
	}
	if rng.Intn(2) == 0 {
		return q
	}
	if rng.Intn(2) == 0 {
		q.Query = strings.ToUpper(pick(rng, liveWords)[:2])
	}
	if rng.Intn(3) == 0 {
		q.Company = pick(rng, liveCompanies).slug
	}
	if rng.Intn(3) == 0 {
		q.Roles = subset(rng, RoleOptions, 0.3)
	}
	if rng.Intn(4) == 0 {
		q.Regions = subset(rng, RegionOptions, 0.4)
	}
	if rng.Intn(4) == 0 {
		q.Terms = subset(rng, TermOptions, 0.4)
	}
	if rng.Intn(4) == 0 {
		q.Durations = subset(rng, DurationOptions, 0.4)
	}
	if rng.Intn(5) == 0 {
		after := liveBase.Add(-time.Duration(rng.Intn(200)) * 24 * time.Hour)
		q.PostedAfter = &after
	}
	return q
}

func asJSON(t *testing.T, values ...any) string {
	t.Helper()
	body, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// scribble overwrites everything a caller was handed. Results belong to the
// caller, so this must not reach the shared set.
func scribble(page FamilyPage, options []CompanyOption) {
	for i := range page.Families {
		f := &page.Families[i]
		for _, list := range [][]string{f.Roles, f.Regions, f.Terms} {
			for j := range list {
				list[j] = "scribbled"
			}
		}
		for j := range f.DurationMonths {
			f.DurationMonths[j] = -1
		}
		for j := range f.Postings {
			for k := range f.Postings[j].Locations {
				f.Postings[j].Locations[k] = "scribbled"
			}
			f.Postings[j] = JobPosting{ID: "scribbled"}
		}
		*f = JobFamily{RoleFamilyID: "scribbled"}
	}
	for i := range options {
		options[i] = CompanyOption{Slug: "scribbled"}
	}
}

// Every answer of the sharing store equals what the old request path computes
// from the same dump, kill switch and clock, through clocks that jump both
// ways, kill-switch edits, new dumps and apply-host mode changes.
func TestLiveSetMatchesUnsharedPath(t *testing.T) {
	ctx := context.Background()
	shared, steps := 0, 0
	for seed := range int64(30) {
		rng := rand.New(rand.NewSource(seed))
		world := &liveWorld{}
		dump := randomDump(rng)
		world.set(dump, `{}`)
		now := liveBase
		world.at(now)
		t.Setenv("OPENINTERN_APPLY_HOSTS", "off")
		store := world.store()
		for step := range 150 {
			switch rng.Intn(12) {
			case 0:
				world.set(nil, randomKill(rng, dump))
			case 1:
				// A new dump under the same kill switch.
				dump = randomDump(rng)
				world.set(dump, string(world.kill))
				now = now.Add(2 * DumpRefreshInterval)
			case 2:
				t.Setenv("OPENINTERN_APPLY_HOSTS", pick(rng, []string{"off", "enforce"}))
			}
			if rng.Intn(3) > 0 {
				now = randomClock(rng, dump, now)
			}
			world.at(now)
			before := store.liveCache.Load()
			where := fmt.Sprintf("seed %d step %d at %s", seed, step, stamp(now))

			for range 3 {
				q := randomQuery(rng, dump)
				got, gotErr := store.Query(ctx, q)
				want, wantErr := referenceQuery(store, ctx, q)
				if g, w := asJSON(t, got, gotErr), asJSON(t, want, wantErr); g != w {
					t.Fatalf("%s: Query(%+v)\n got %s\nwant %s", where, q, g, w)
				}
				scribble(got, nil)
			}
			options, optionsSource, err := store.CompanyOptions(ctx)
			wantOptions, wantSource, wantErr := referenceCompanyOptions(store, ctx)
			if g, w := asJSON(t, options, optionsSource, err), asJSON(t, wantOptions, wantSource, wantErr); g != w {
				t.Fatalf("%s: CompanyOptions\n got %s\nwant %s", where, g, w)
			}
			scribble(FamilyPage{}, options)
			stats, err1 := store.CorpusStats(ctx)
			status, err2 := store.DumpStatus(ctx)
			wantStats, wantStatus, wantErr := referenceCounts(store, ctx)
			if g, w := asJSON(t, stats, status, err1, err2), asJSON(t, wantStats, wantStatus, wantErr, wantErr); g != w {
				t.Fatalf("%s: counts\n got %s\nwant %s", where, g, w)
			}
			jobs, _, err := store.liveJobs(ctx)
			wantJobs, _, wantErr := referenceLiveJobs(store, ctx)
			if g, w := asJSON(t, jobs, err), asJSON(t, wantJobs, wantErr); g != w {
				t.Fatalf("%s: live jobs\n got %s\nwant %s", where, g, w)
			}
			steps++
			if before != nil && store.liveCache.Load() == before {
				shared++
			}
			if c := store.liveCache.Load(); c != nil && c.until-c.from > liveSetMaxAge.Milliseconds() {
				t.Fatalf("%s: a set may be shared for %d ms", where, c.until-c.from)
			}
		}
	}
	// The comparison means little unless requests did share a set.
	if shared < steps/10 {
		t.Fatalf("only %d of %d steps reused the shared set", shared, steps)
	}
}

// A long-lived store answers every public method exactly as a store created
// for that one call does.
func TestLiveSetMatchesFreshStore(t *testing.T) {
	ctx := context.Background()
	t.Setenv("OPENINTERN_APPLY_HOSTS", "enforce")
	for seed := range int64(12) {
		rng := rand.New(rand.NewSource(1000 + seed))
		world := &liveWorld{}
		dump := randomDump(rng)
		world.set(dump, `{}`)
		now := liveBase.Add(-30 * 24 * time.Hour)
		world.at(now)
		long := world.store()
		answers := func(s *Store, q FamilyQuery, job model.DumpJob) string {
			page, e1 := s.Query(ctx, q)
			options, _, e2 := s.CompanyOptions(ctx)
			companies, _, e3 := s.Companies(ctx, true)
			stats, e4 := s.CorpusStats(ctx)
			hero, e5 := s.HeroPreview(ctx)
			status, e6 := s.DumpStatus(ctx)
			sitemap, e7 := s.SitemapEntries(ctx, 1000)
			detail, _, e8 := s.Job(ctx, strings.ToUpper(job.ID))
			byPrefix, _, e9 := s.JobByCompanyAndIDPrefix(ctx, job.Company.Slug, job.ID[:8])
			return asJSON(t, page, options, companies, stats, hero, status, sitemap, detail, byPrefix, e1, e2, e3, e4, e5, e6, e7, e8, e9)
		}
		for step := range 80 {
			if rng.Intn(6) == 0 {
				world.set(nil, randomKill(rng, dump))
			}
			// Forward only, so both stores read the same kill switch.
			if next := randomClock(rng, dump, now); next.After(now) && next.Before(liveBase.Add(500*24*time.Hour)) {
				now = next
			} else {
				now = now.Add(time.Millisecond)
			}
			world.at(now)
			q, job := randomQuery(rng, dump), pick(rng, dump.Jobs)
			got := answers(long, q, job)
			if want := answers(world.store(), q, job); got != want {
				t.Fatalf("seed %d step %d at %s: %+v\n got %s\nwant %s", seed, step, stamp(now), q, got, want)
			}
		}
	}
}

// The reasoning the shared set rests on, asked of the rule itself: a job that
// is not public stays that way as the clock advances, and a job public at two
// instants is public between them. freshUntil is the exact last instant.
func TestPublicOnlyEverEnds(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	instant := func(job model.DumpJob) int64 {
		end, _ := freshUntil(job)
		switch rng.Intn(4) {
		case 0:
			return end + int64(rng.Intn(5)) - 2
		case 1:
			return rng.Int63n(proven.NatLimit)
		}
		return liveBase.UnixMilli() + rng.Int63n(800*proven.DayMS) - 400*proven.DayMS
	}
	public := func(job model.DumpJob, ms int64) bool { return defaultPublic(job, time.UnixMilli(ms)) }
	everPublic := 0
	for n := range 20000 {
		job := randomJob(rng, n)
		at := []int64{instant(job), instant(job), instant(job)}
		sort.Slice(at, func(i, j int) bool { return at[i] < at[j] })
		if at[0] < 0 {
			continue
		}
		a, b, c := public(job, at[0]), public(job, at[1]), public(job, at[2])
		if (!a && (b || c)) || (!b && c) {
			t.Fatalf("job %+v became public: %v at %d, %v at %d, %v at %d", job, a, at[0], b, at[1], c, at[2])
		}
		if a && c && !b {
			t.Fatalf("job %+v was not public between two public instants", job)
		}
		if a {
			everPublic++
			end, ok := freshUntil(job)
			if !ok || end < at[0] || !public(job, end) || public(job, end+1) {
				t.Fatalf("job %+v: freshUntil = %d, %v is not its last public instant", job, end, ok)
			}
		}
	}
	if everPublic < 1000 {
		t.Fatalf("only %d jobs were ever public", everPublic)
	}
}

func liveTestJob(id, slug, url string, seen time.Time, terms ...model.TermYear) model.DumpJob {
	return model.DumpJob{
		ID: id, Title: "Software Intern " + id, Company: model.DumpCompanyRef{Name: slug, Slug: slug, ATS: "greenhouse"},
		ApplyURL: url, Roles: []string{"software"}, TermYears: terms,
		FirstSeenAt: stamp(seen), LastSeenAt: stamp(seen),
	}
}

// seen lists, for each way a visitor can reach job listings, whether the job
// is still there. Each entry is one request.
func seenBy(store *Store, job model.DumpJob) map[string]func() bool {
	ctx := context.Background()
	return map[string]func() bool{
		"board": func() bool {
			page, _ := store.Query(ctx, FamilyQuery{Limit: 100})
			for _, family := range page.Families {
				for _, posting := range family.Postings {
					if posting.ID == job.ID {
						return true
					}
				}
			}
			return false
		},
		"search": func() bool {
			page, _ := store.Query(ctx, FamilyQuery{Limit: 100, Query: job.ID, Sort: SortPosted})
			return page.Total > 0
		},
		"job": func() bool {
			detail, _, _ := store.Job(ctx, job.ID)
			return detail != nil
		},
		"job page": func() bool {
			detail, _, _ := store.JobByCompanyAndIDPrefix(ctx, job.Company.Slug, strings.ReplaceAll(job.ID, "-", "")[:8])
			return detail != nil
		},
		"sitemap": func() bool {
			entries, _ := store.SitemapEntries(ctx, -1)
			for _, entry := range entries {
				if strings.Contains(entry.Path, strings.ReplaceAll(job.ID, "-", "")[:8]) {
					return true
				}
			}
			return false
		},
		"company filter": func() bool {
			options, _, _ := store.CompanyOptions(ctx)
			for _, option := range options {
				if option.Slug == job.Company.Slug {
					return true
				}
			}
			return false
		},
		"company count": func() bool {
			companies, _, _ := store.Companies(ctx, false)
			for _, company := range companies {
				if company.Slug == job.Company.Slug {
					return company.ActiveJobs > 0
				}
			}
			return false
		},
		"status": func() bool {
			status, _ := store.DumpStatus(ctx)
			return status.ActiveJobs == 2
		},
		"stats": func() bool {
			stats, _ := store.CorpusStats(ctx)
			return stats.ActiveCompanies == 2
		},
	}
}

// A listing added to the kill switch by job, company or host is gone from
// the first request that reads the changed kill switch, whichever request
// that is, and is back as soon as the entry is removed.
func TestKillSwitchTakesEffectOnNextRequest(t *testing.T) {
	t.Setenv("OPENINTERN_APPLY_HOSTS", "off")
	target := liveTestJob("aaaaaaaa-0000-4000-8000-000000000001", "target", "https://target.example/apply", liveBase)
	other := liveTestJob("bbbbbbbb-0000-4000-8000-000000000002", "other", "https://other.example/apply", liveBase)
	for _, kill := range []string{
		`{"jobs":["AAAAAAAA-0000-4000-8000-000000000001"]}`,
		`{"companies":["target"]}`,
		`{"hosts":["target.example"]}`,
	} {
		world := &liveWorld{}
		world.set(&model.JobsDump{GeneratedAt: stamp(liveBase), Count: 2, Jobs: []model.DumpJob{target, other}}, `{}`)
		now := liveBase
		world.at(now)
		store := world.store()
		checks := seenBy(store, target)
		for name, first := range checks {
			world.set(nil, `{}`)
			now = now.Add(time.Millisecond)
			world.at(now)
			for warm, check := range checks {
				if !check() || !check() {
					t.Fatalf("%s: %s does not show the job before the kill", kill, warm)
				}
			}
			shared := store.liveCache.Load()
			if _, _, err := store.liveJobs(context.Background()); err != nil || store.liveCache.Load() != shared {
				t.Fatalf("%s: the public set was not shared before the kill (%v)", kill, err)
			}

			world.set(nil, kill)
			now = now.Add(time.Millisecond)
			world.at(now)
			if first() {
				t.Fatalf("%s: %s still shows the job on the next request", kill, name)
			}
			for later, check := range checks {
				if check() {
					t.Fatalf("%s: %s shows the job after %s did not", kill, later, name)
				}
			}
			if detail, _, _ := store.Job(context.Background(), other.ID); detail == nil {
				t.Fatalf("%s: the other job went too", kill)
			}

			world.set(nil, `{}`)
			now = now.Add(time.Millisecond)
			world.at(now)
			if !first() {
				t.Fatalf("%s: %s does not show the job once the kill is lifted", kill, name)
			}
		}
	}
}

// A job is public up to and including its freshness deadline and gone on the
// first request after it, for an age limit and for an apply-by date.
func TestStaleJobLeavesOnNextRequest(t *testing.T) {
	t.Setenv("OPENINTERN_APPLY_HOSTS", "off")
	seen := time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC)
	aged := liveTestJob("aaaaaaaa-0000-4000-8000-000000000001", "aged", "https://aged.example/apply", seen)
	winter := liveTestJob("bbbbbbbb-0000-4000-8000-000000000002", "winter", "https://winter.example/apply", seen, model.TermYear{Term: "winter", Year: 2027})
	summer := liveTestJob("cccccccc-0000-4000-8000-000000000003", "summer", "https://summer.example/apply", seen, model.TermYear{Term: "summer", Year: 2028})
	world := &liveWorld{}
	world.set(&model.JobsDump{GeneratedAt: stamp(liveBase), Count: 3, Jobs: []model.DumpJob{aged, winter, summer}}, `{}`)
	store := world.store()

	agedEnd := seen.Add(time.Duration(proven.MaxAgeDaysNoTerm) * 24 * time.Hour)
	winterEnd := time.Date(2026, time.December, 31, 23, 59, 59, 0, time.UTC)
	for _, test := range []struct {
		job     model.DumpJob
		end     time.Time
		visible int // jobs public up to the deadline
	}{{aged, agedEnd, 3}, {winter, winterEnd, 2}} {
		for name, first := range seenBy(store, test.job) {
			if name == "status" || name == "stats" {
				continue
			}
			checks := seenBy(store, test.job)
			world.at(test.end.Add(-liveSetMaxAge / 2))
			for warm, check := range checks {
				if warm != "status" && warm != "stats" && !check() {
					t.Fatalf("%s: %s does not show the job shortly before its deadline", test.job.Company.Slug, warm)
				}
			}
			shared := store.liveCache.Load()
			world.at(test.end)
			if !first() {
				t.Fatalf("%s: %s does not show the job at its deadline", test.job.Company.Slug, name)
			}
			if store.liveCache.Load() != shared {
				t.Fatalf("%s: the public set was rebuilt before the deadline", test.job.Company.Slug)
			}
			if status, _ := store.DumpStatus(context.Background()); status.ActiveJobs != test.visible {
				t.Fatalf("%s: %d jobs at the deadline, want %d", test.job.Company.Slug, status.ActiveJobs, test.visible)
			}
			world.at(test.end.Add(time.Millisecond))
			if first() {
				t.Fatalf("%s: %s still shows the job a millisecond after its deadline", test.job.Company.Slug, name)
			}
			if status, _ := store.DumpStatus(context.Background()); status.ActiveJobs != test.visible-1 {
				t.Fatalf("%s: %d jobs after the deadline, want %d", test.job.Company.Slug, status.ActiveJobs, test.visible-1)
			}
		}
	}
}

// A new dump replaces the shared set on the first request that loads it, and
// a kill-switch set changed in place counts as changed.
func TestNewDumpAndEditedKillSetTakeEffectOnNextRequest(t *testing.T) {
	ctx := context.Background()
	t.Setenv("OPENINTERN_APPLY_HOSTS", "off")
	gone := liveTestJob("aaaaaaaa-0000-4000-8000-000000000001", "gone", "https://gone.example/apply", liveBase)
	kept := liveTestJob("bbbbbbbb-0000-4000-8000-000000000002", "kept", "https://kept.example/apply", liveBase)
	world := &liveWorld{}
	world.set(&model.JobsDump{GeneratedAt: stamp(liveBase), Count: 2, Jobs: []model.DumpJob{gone, kept}}, `{}`)
	world.at(liveBase)
	store := world.store()
	ids := func() string {
		page, err := store.Query(ctx, FamilyQuery{Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, family := range page.Families {
			ids = append(ids, family.Company.Slug)
		}
		sort.Strings(ids)
		return strings.Join(ids, " ")
	}
	if ids() != "gone kept" || ids() != "gone kept" {
		t.Fatal("both jobs should be on the board")
	}

	world.set(&model.JobsDump{GeneratedAt: stamp(liveBase), Count: 1, Jobs: []model.DumpJob{kept}}, `{}`)
	world.at(liveBase.Add(DumpRefreshInterval))
	if got := ids(); got != "kept" {
		t.Fatalf("first request after the new dump shows %q", got)
	}

	// A dump that is loaded again well inside a set's lifetime.
	quick := NewStore(Options{
		DumpSource:  "http://state.invalid/jobs.json",
		HTTPClient:  &http.Client{Transport: world},
		Now:         func() time.Time { return time.UnixMilli(world.ms.Load()).UTC() },
		DumpRefresh: time.Second,
	})
	board := func() int {
		page, err := quick.Query(ctx, FamilyQuery{Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		return page.Total
	}
	if board() != 1 || board() != 1 {
		t.Fatal("one job should be on the board")
	}
	world.set(&model.JobsDump{GeneratedAt: stamp(liveBase), Count: 2, Jobs: []model.DumpJob{gone, kept}}, `{}`)
	world.ms.Add(1000)
	if got := board(); got != 2 {
		t.Fatalf("first request after a dump reloaded within the minute shows %d jobs", got)
	}

	ks, err := store.RefreshKillSwitch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ks.Companies["kept"] = struct{}{}
	if got := ids(); got != "" {
		t.Fatalf("first request after the kill set was edited shows %q", got)
	}
}

// With the dump, the kill switch, the mode and every deadline unchanged, a
// set is still dropped once it is a minute old, and the rebuilt one gives the
// same answers.
func TestLiveSetIsRebuiltAfterAMinute(t *testing.T) {
	ctx := context.Background()
	t.Setenv("OPENINTERN_APPLY_HOSTS", "off")
	rng := rand.New(rand.NewSource(11))
	dump := randomDump(rng)
	world := &liveWorld{}
	world.set(dump, `{"companies":["figma"]}`)
	// Off the grid of deadlines the random jobs have.
	now := liveBase.Add(time.Hour)
	world.at(now)
	store := world.store()
	queries := []FamilyQuery{{Limit: 27}, {Limit: 100, Sort: SortPrestige}, {Limit: 27, Sort: SortPosted, Query: "int"}}
	answers := func() string {
		var out []any
		for _, q := range queries {
			page, err := store.Query(ctx, q)
			out = append(out, page, err)
		}
		options, _, err := store.CompanyOptions(ctx)
		status, err2 := store.DumpStatus(ctx)
		sitemap, err3 := store.SitemapEntries(ctx, -1)
		return asJSON(t, append(out, options, err, status, err2, sitemap, err3)...)
	}
	if liveSetMaxAge != time.Minute {
		t.Fatalf("a set may be shared for %s; the limit is one minute", liveSetMaxAge)
	}
	want := answers()
	loadedDump, built := store.liveCache.Load().dump, 1
	for range 5 {
		set := store.liveCache.Load()
		for _, age := range []time.Duration{time.Millisecond, 30 * time.Second, liveSetMaxAge} {
			world.at(now.Add(age))
			if got := answers(); got != want {
				t.Fatalf("answers changed %s into a set's life", age)
			}
			if store.liveCache.Load() != set {
				t.Fatalf("the set was rebuilt after %s, before its minute was over", age)
			}
		}
		now = now.Add(liveSetMaxAge + time.Millisecond)
		world.at(now)
		if got := answers(); got != want {
			t.Fatalf("answers changed across the rebuild\n got %s\nwant %s", got, want)
		}
		next := store.liveCache.Load()
		if next == set {
			t.Fatal("the set is still shared a millisecond past its minute")
		}
		if next.dump != loadedDump || next.from != now.UnixMilli() {
			t.Fatalf("rebuilt from another dump or clock: from %d at %d", next.from, now.UnixMilli())
		}
		built++
	}
	if built != 6 {
		t.Fatalf("%d builds", built)
	}
}

// A set is built under the one mode it is handed, whatever the environment
// says while it is being built.
func TestBuildAsksTheGateInTheModeItWasGiven(t *testing.T) {
	offList := liveTestJob("aaaaaaaa-0000-4000-8000-000000000001", "stripe", "https://evil.example/apply", liveBase)
	onList := liveTestJob("bbbbbbbb-0000-4000-8000-000000000002", "stripe", "https://stripe.com/jobs/listing/1", liveBase)
	dump := &model.JobsDump{GeneratedAt: stamp(liveBase), Count: 2, Jobs: []model.DumpJob{offList, onList}}
	store := NewStore(Options{DumpSource: "unused"})
	for _, test := range []struct {
		environment string
		mode        registry.ApplyHostMode
		want        int
	}{
		{"off", registry.ApplyHostsEnforce, 1},
		{"enforce", registry.ApplyHostsOff, 2},
		{"enforce", registry.ApplyHostsWarn, 2},
		{"off", registry.ApplyHostsOff, 2},
		{"enforce", registry.ApplyHostsEnforce, 1},
	} {
		t.Setenv("OPENINTERN_APPLY_HOSTS", test.environment)
		set := store.buildLive(dump, emptyKillSwitch(), test.mode, liveBase)
		if len(set.jobs) != test.want || set.mode != test.mode {
			t.Errorf("environment %q, built as %q: %d jobs filed under %q, want %d", test.environment, test.mode, len(set.jobs), set.mode, test.want)
		}
	}

	// A replaced gate is asked as it is.
	asked := 0
	replaced := NewStore(Options{DumpSource: "unused", ApplyURLAllowed: func(string, string) bool { asked++; return false }})
	if set := replaced.buildLive(dump, emptyKillSwitch(), registry.ApplyHostsOff, liveBase); len(set.jobs) != 0 || asked != 2 {
		t.Fatalf("replaced gate: %d jobs, asked %d times", len(set.jobs), asked)
	}
}

// The apply-host mode is read on every request too.
func TestApplyHostModeTakesEffectOnNextRequest(t *testing.T) {
	t.Setenv("OPENINTERN_APPLY_HOSTS", "off")
	offList := liveTestJob("aaaaaaaa-0000-4000-8000-000000000001", "stripe", "https://evil.example/apply", liveBase)
	onList := liveTestJob("bbbbbbbb-0000-4000-8000-000000000002", "stripe", "https://stripe.com/jobs/listing/1", liveBase)
	world := &liveWorld{}
	world.set(&model.JobsDump{GeneratedAt: stamp(liveBase), Count: 2, Jobs: []model.DumpJob{offList, onList}}, `{}`)
	world.at(liveBase)
	store := world.store()
	count := func() int {
		status, err := store.DumpStatus(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return status.ActiveJobs
	}
	if count() != 2 || count() != 2 {
		t.Fatal("both jobs should be public with the check off")
	}
	t.Setenv("OPENINTERN_APPLY_HOSTS", "enforce")
	if got := count(); got != 1 {
		t.Fatalf("%d jobs on the first request in enforce mode, want 1", got)
	}
	t.Setenv("OPENINTERN_APPLY_HOSTS", "off")
	if got := count(); got != 2 {
		t.Fatalf("%d jobs on the first request with the check off again, want 2", got)
	}
}

// A store whose publishing rules were replaced keeps nothing between
// requests, and a clock outside the rule's range leaves nothing behind.
func TestLiveSetNotSharedWhenItCannotBeTrusted(t *testing.T) {
	ctx := context.Background()
	t.Setenv("OPENINTERN_APPLY_HOSTS", "off")
	job := liveTestJob("aaaaaaaa-0000-4000-8000-000000000001", "target", "https://target.example/apply", liveBase)
	world := &liveWorld{}
	world.set(&model.JobsDump{GeneratedAt: stamp(liveBase), Count: 1, Jobs: []model.DumpJob{job}}, `{}`)
	world.at(liveBase)

	public, delisted, allowed := true, false, true
	for name, opts := range map[string]Options{
		"IsPublic":        {IsPublic: func(model.DumpJob, time.Time) bool { return public }},
		"IsDelisted":      {IsDelisted: func(string) bool { return delisted }},
		"ApplyURLAllowed": {ApplyURLAllowed: func(string, string) bool { return allowed }},
	} {
		public, delisted, allowed = true, false, true
		opts.DumpSource, opts.HTTPClient = "http://state.invalid/jobs.json", &http.Client{Transport: world}
		opts.Now = func() time.Time { return liveBase }
		store := NewStore(opts)
		if status, err := store.DumpStatus(ctx); err != nil || status.ActiveJobs != 1 {
			t.Fatalf("%s: %+v, %v", name, status, err)
		}
		public, delisted, allowed = false, true, false
		if status, _ := store.DumpStatus(ctx); status.ActiveJobs != 0 {
			t.Fatalf("%s: the replaced rule was not asked again", name)
		}
	}

	// The dump and kill switch stay loaded while the clock goes back and
	// returns, so only the clock decides what is reused.
	store := world.store()
	if status, err := store.DumpStatus(ctx); err != nil || status.ActiveJobs != 1 {
		t.Fatalf("at the start: %+v, %v", status, err)
	}
	world.at(time.Time{})
	if status, err := store.DumpStatus(ctx); err != nil || status.ActiveJobs != 0 {
		t.Fatalf("before 1970: %+v, %v", status, err)
	}
	world.at(liveBase)
	if status, _ := store.DumpStatus(ctx); status.ActiveJobs != 1 {
		t.Fatal("the empty set from an out-of-range clock was kept")
	}

	// The same within one set's lifetime: a job first seen at the epoch, the
	// clock one millisecond before it and then one after.
	early := liveTestJob("cccccccc-0000-4000-8000-000000000003", "early", "https://early.example/apply", time.UnixMilli(0), model.TermYear{Term: "summer", Year: 2028})
	world.set(&model.JobsDump{GeneratedAt: stamp(liveBase), Count: 1, Jobs: []model.DumpJob{early}}, `{}`)
	world.at(time.UnixMilli(-1))
	store = world.store()
	if status, err := store.DumpStatus(ctx); err != nil || status.ActiveJobs != 0 {
		t.Fatalf("a millisecond before 1970: %+v, %v", status, err)
	}
	world.at(time.UnixMilli(1))
	if status, _ := store.DumpStatus(ctx); status.ActiveJobs != 1 {
		t.Fatal("the empty set from a millisecond before 1970 was kept")
	}
}

// Many requests at once while the kill switch flips and the clock advances.
// Every answer is one of the two correct ones; run with -race.
func TestLiveSetConcurrentRequests(t *testing.T) {
	ctx := context.Background()
	t.Setenv("OPENINTERN_APPLY_HOSTS", "off")
	rng := rand.New(rand.NewSource(3))
	dump := randomDump(rng)
	kills := []string{`{}`, fmt.Sprintf(`{"jobs":[%q],"companies":["figma"]}`, dump.Jobs[0].ID)}
	queries := []FamilyQuery{{Limit: 27}, {Limit: 100, Sort: SortPrestige}, {Limit: 27, Sort: SortPosted, Offset: 3}, {Limit: 27, Query: "int"}, {Limit: 5, Company: "stripe"}}
	// Four requests; each is answered under one kill switch or the other.
	answer := func(s *Store, q int) [4]string {
		page, e1 := s.Query(ctx, queries[q])
		pageJSON := asJSON(t, page, e1)
		options, _, e2 := s.CompanyOptions(ctx)
		optionsJSON := asJSON(t, options, e2)
		status, e3 := s.DumpStatus(ctx)
		sitemap, e4 := s.SitemapEntries(ctx, -1)
		scribble(page, options)
		return [4]string{pageJSON, optionsJSON, asJSON(t, status, e3), asJSON(t, sitemap, e4)}
	}

	world := &liveWorld{}
	// Off the grid of deadlines the random jobs have, so only the kill
	// switch changes an answer while the clock advances.
	world.at(liveBase.Add(time.Hour))
	var want [2][][4]string
	for k, kill := range kills {
		world.set(dump, kill)
		fresh := world.store()
		for q := range queries {
			want[k] = append(want[k], answer(fresh, q))
		}
	}
	if want[0][0] == want[1][0] {
		t.Fatal("the two kill switches give the same board")
	}

	world.set(nil, kills[0])
	store := world.store()
	var wg sync.WaitGroup
	var stop atomic.Bool
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; !stop.Load(); i++ {
				q := (g + i) % len(queries)
				for part, got := range answer(store, q) {
					if got != want[0][q][part] && got != want[1][q][part] {
						t.Errorf("query %d part %d: got %s, want %s or %s", q, part, got, want[0][q][part], want[1][q][part])
						return
					}
				}
			}
		}()
	}
	last := 0
	for flip := range 300 {
		last = flip % 2
		world.set(nil, kills[last])
		world.ms.Add(1)
		time.Sleep(200 * time.Microsecond)
	}
	stop.Store(true)
	wg.Wait()
	world.ms.Add(1)
	for q := range queries {
		if got := answer(store, q); got != want[last][q] {
			t.Fatalf("after the last flip, query %d: got %s, want %s", q, got, want[last][q])
		}
	}
}
