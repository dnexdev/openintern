package board

import (
	"context"
	"maps"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/dnexdev/openintern/internal/model"
	"github.com/dnexdev/openintern/internal/proven"
	"github.com/dnexdev/openintern/internal/registry"
)

// liveSet is the public part of one dump, with the orderings and pages every
// request used to rebuild. Requests share it while nothing that decides
// visibility has changed: the same dump, the same kill-switch sets, the same
// apply-host mode, and a clock inside [from, until]. Everything in it is
// read-only.
//
// No set is shared for longer than liveSetMaxAge. Nothing known needs that
// limit; it is there so that a cause of staleness nobody has thought of
// cannot outlast it.
type liveSet struct {
	dump        *model.JobsDump
	ks          KillSwitch // its own copies of the three sets
	mode        registry.ApplyHostMode
	from, until int64 // Unix milliseconds, the unit freshness is decided in
	jobs        []model.DumpJob

	newest  [2]func() []model.DumpJob // jobs newest first: by first seen, by posted
	pages   [3]func() []familyAcc     // the unfiltered board in each sort
	options func() []CompanyOption
}

const liveSetMaxAge = time.Minute

func (c *liveSet) holds(dump *model.JobsDump, ks KillSwitch, mode registry.ApplyHostMode, nowMS int64) bool {
	return c != nil && c.dump == dump && c.mode == mode && c.from <= nowMS && nowMS <= c.until &&
		maps.Equal(c.ks.Jobs, ks.Jobs) && maps.Equal(c.ks.Companies, ks.Companies) && maps.Equal(c.ks.Hosts, ks.Hosts)
}

// freshUntil is the last millisecond the freshness rule can still call a job
// fresh: its latest apply-by date, or its age limit when it names no term.
func freshUntil(job model.DumpJob) (int64, bool) {
	if len(job.TermYears) > 0 {
		last := int64(math.MinInt64)
		for _, ty := range job.TermYears {
			last = max(last, proven.ApplyByDate(proven.TermYearLike{Term: ty.Term, Year: ty.Year}).UnixMilli())
		}
		return last, true
	}
	anchor := job.FirstSeenAt
	if job.PostedAt != nil {
		anchor = *job.PostedAt
	}
	t, ok := parseTimestamp(anchor)
	return t.UnixMilli() + proven.MaxAgeDaysNoTerm*proven.DayMS, ok
}

// live returns the public job set for this request. The kill switch, the dump
// and the clock are read on every call, exactly as before; only the work that
// follows from them is shared.
func (s *Store) live(ctx context.Context) (*liveSet, error) {
	ks, err := s.RefreshKillSwitch(ctx)
	if err != nil {
		// No list of what to hide: show nothing.
		return nil, err
	}
	dump, err := s.jobsDump(ctx)
	if err != nil {
		return nil, err
	}
	mode := registry.ApplyHostModeFromEnv()
	now := s.now()
	if c := s.liveCache.Load(); c.holds(dump, ks, mode, now.UnixMilli()) {
		return c, nil
	}
	// The freshness rule is only defined on [0, NatLimit) milliseconds, and a
	// replaced publishing rule can answer anything: share nothing then.
	if ms := now.UnixMilli(); !s.shareLive || ms < 0 || ms >= proven.NatLimit {
		return s.buildLive(dump, ks, mode, now), nil
	}

	// One build at a time, so a burst after a change does the work once.
	s.liveBuild.Lock()
	defer s.liveBuild.Unlock()
	now = s.now()
	if c := s.liveCache.Load(); c.holds(dump, ks, mode, now.UnixMilli()) {
		return c, nil
	}
	c := s.buildLive(dump, ks, mode, now)
	s.liveCache.Store(c)
	return c, nil
}

// publishable is the part of visibility that does not depend on the clock:
// the hand-kept delist, the kill switch and the apply-host gate.
func (s *Store) publishable(job model.DumpJob, ks KillSwitch, applyURLAllowed func(companySlug, applyURL string) bool) bool {
	if s.isDelisted(job.ID) || killed(job.Company.Slug, job.ID, job.ApplyURL, ks) {
		return false
	}
	return applyURLAllowed(job.Company.Slug, job.ApplyURL)
}

func (s *Store) buildLive(dump *model.JobsDump, ks KillSwitch, mode registry.ApplyHostMode, now time.Time) *liveSet {
	nowMS := now.UnixMilli()
	c := &liveSet{
		dump:  dump,
		ks:    KillSwitch{Jobs: maps.Clone(ks.Jobs), Companies: maps.Clone(ks.Companies), Hosts: maps.Clone(ks.Hosts)},
		mode:  mode,
		from:  nowMS,
		until: nowMS + liveSetMaxAge.Milliseconds(),
		jobs:  make([]model.DumpJob, 0, len(dump.Jobs)),
	}
	// The registry's gate reads the mode from the environment on every call.
	// The whole set is built under the one mode it is filed under instead. A
	// replaced gate is asked as it is; its sets are never shared.
	applyURLAllowed := s.applyURLAllowed
	if s.shareLive {
		allowlist := registry.Default()
		applyURLAllowed = func(companySlug, applyURL string) bool {
			return allowlist.ApplyURLAllowed(companySlug, applyURL, mode)
		}
	}
	for _, job := range dump.Jobs {
		if !s.publishable(job, ks, applyURLAllowed) || !s.isPublic(job, now) {
			// Not public now means not public later either: a stale job stays
			// stale (law fr_stale_monotone) and the other reasons do not
			// depend on the clock.
			continue
		}
		c.jobs = append(c.jobs, job)
		// The set holds until the first of its jobs goes stale. The rule is
		// asked again at that instant: public now and public then means
		// public in between (the same law), and a deadline computed wrongly
		// can only end the sharing early, never keep a stale job.
		end, ok := freshUntil(job)
		if !ok || end < nowMS || !s.isPublic(job, time.UnixMilli(end)) {
			end = nowMS
		}
		c.until = min(c.until, end)
	}
	c.jobs = slices.Clip(c.jobs)

	for i, by := range []FamilySort{SortFirstSeen, SortPosted} {
		c.newest[i] = sync.OnceValue(func() []model.DumpJob { return newestFirst(c.jobs, by) })
	}
	for i, by := range []FamilySort{SortFirstSeen, SortPosted, SortPrestige} {
		c.pages[i] = sync.OnceValue(func() []familyAcc {
			return orderFamilies(familiesFromJobs(c.newestBy(by), FamilyQuery{Sort: by}), by)
		})
	}
	c.options = sync.OnceValue(func() []CompanyOption { return companyOptions(c.jobs) })
	return c
}

func (c *liveSet) newestBy(by FamilySort) []model.DumpJob {
	if by == SortPosted {
		return c.newest[1]()
	}
	return c.newest[0]()
}

// families is the whole ordered result of a query, before paging. opts.Sort
// must be one of the three sorts.
func (c *liveSet) families(opts FamilyQuery) []familyAcc {
	if !opts.filtered() {
		switch opts.Sort {
		case SortPosted:
			return c.pages[1]()
		case SortPrestige:
			return c.pages[2]()
		}
		return c.pages[0]()
	}
	return orderFamilies(familiesFromJobs(matchJobs(c.newestBy(opts.Sort), opts), opts), opts.Sort)
}

func (q FamilyQuery) filtered() bool {
	return q.Query != "" || q.Company != "" || len(q.Roles) > 0 || len(q.Regions) > 0 ||
		len(q.Terms) > 0 || len(q.Durations) > 0 || q.PostedAfter != nil
}

// newestFirst returns a sorted copy. Ties keep the dump's order, so filtering
// the result gives the same order as sorting the filtered jobs.
func newestFirst(jobs []model.DumpJob, by FamilySort) []model.DumpJob {
	at := make([]time.Time, len(jobs))
	order := make([]int, len(jobs))
	for i, job := range jobs {
		at[i], order[i] = sortTimestamp(job, by), i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		switch {
		case at[a].After(at[b]):
			return -1
		case at[b].After(at[a]):
			return 1
		}
		return 0
	})
	out := make([]model.DumpJob, len(jobs))
	for i, from := range order {
		out[i] = jobs[from]
	}
	return out
}
