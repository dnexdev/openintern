package ats

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/dnexdev/openintern/internal/ingest"
	"github.com/dnexdev/openintern/internal/model"
	"github.com/dnexdev/openintern/internal/registry"
	"github.com/dnexdev/openintern/internal/state"
)

// These tests run whole ingests, day after day, with the real Workday
// adapter against a stub tenant. Each starts from jobs stored by a read of
// the whole board, which is how every stored Workday job got there, and
// then switches to searches: the first run after the change.

type wdWorld struct {
	t     *testing.T
	st    *state.State
	board *wdBoard
	reg   *registry.Registry
	day   time.Time
	ids   int
	// fetch reads a board; the adapters' Fetch when nil.
	fetch ingest.Fetcher
}

var (
	wdInternA = wdPosting{title: "Software Engineering Intern", req: "JR90001"}
	wdYearAt  = wdPosting{title: "Software Engineer, Year at Acme", req: "JR90002"}
	wdCoop    = wdPosting{title: "Software Engineering Co-Op", req: "JR90003"}
	wdInternD = wdPosting{title: "Data Engineering Intern", req: "JR90004"}
	wdAllFour = []string{wdInternD.title, wdYearAt.title, wdCoop.title, wdInternA.title}
)

// newWdWorld stores the four internships of a 30-posting board by reading
// the board whole.
func newWdWorld(t *testing.T) *wdWorld { return newWdWorldWith(t, "", nil) }

// newWdWorldWith is a world with more companies (registry YAML) and its own
// way to read their boards.
func newWdWorldWith(t *testing.T, companies string, fetch ingest.Fetcher) *wdWorld {
	t.Helper()
	reg, err := registry.Load(fstest.MapFS{
		"companies/all.yaml": {Data: []byte("companies:\n  - name: Acme\n    slug: acme\n    ats: workday\n" +
			"    board_token: " + wdToken + "\n    careers_url: https://acme.wd1.myworkdayjobs.com/Careers\n" + companies)},
		"curated/tier-1.yaml": {Data: []byte("slugs:\n  - acme\n")},
		"apply-hosts.tsv":     {Data: []byte("company\thost\tpath_prefix\tadded\tnote\n")},
		"company-aliases.tsv": {Data: []byte("old_slug\tnew_slug\tdate\tnote\n")},
		"job-aliases.tsv":     {Data: []byte("old_job_id\tnew_job_id\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	w := &wdWorld{t: t, st: state.New(), reg: reg, fetch: fetch, day: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC),
		board: wdWith(30, map[int]wdPosting{3: wdInternA, 5: wdYearAt, 8: wdCoop, 9: wdInternD})}
	w.run(true)
	if got := w.active(); !slices.Equal(got, wdAllFour) {
		t.Fatalf("stored %q, want the four internships", got)
	}
	return w
}

// run is one daily ingest; whole reads the board the old way.
func (w *wdWorld) run(whole bool) ingest.Summary {
	w.t.Helper()
	ctx, _ := wdCtx(w.board)
	if whole {
		ctx = withWholeWorkdayBoard(ctx)
	}
	w.board.requests = nil
	fetch := w.fetch
	if fetch == nil {
		fetch = Fetch
	}
	sum, err := ingest.Run(ctx, w.st, ingest.Options{Fetch: fetch, Registry: w.reg, Now: w.day,
		NewID: func() string { w.ids++; return fmt.Sprintf("%08x-0000-4000-8000-000000000000", w.ids) }})
	if err != nil {
		w.t.Fatal(err)
	}
	w.day = w.day.Add(24 * time.Hour)
	return sum
}

func (w *wdWorld) active() (out []string) {
	for _, j := range w.st.Jobs {
		if j.IsActive {
			out = append(out, j.Title)
		}
	}
	slices.Sort(out)
	return out
}

// seenToday reports whether the job's last_seen_at is the day of the last run.
func (w *wdWorld) seenToday(title string) bool {
	for _, j := range w.st.Jobs {
		if j.Title == title {
			return strings.HasPrefix(j.LastSeenAt, w.day.Add(-24*time.Hour).Format("2006-01-02"))
		}
	}
	w.t.Fatalf("no job %q", title)
	return false
}

// grow puts n new ordinary postings in front of the board's own, so every
// stored internship is far past the fortieth posting.
func (w *wdWorld) grow(n int) {
	fresh := wdOrdinary(n)
	for i := range fresh {
		fresh[i].title = "Loader Operator " + fmt.Sprint(i)
		fresh[i].req = fmt.Sprintf("JR5%04d", i)
	}
	w.board.postings = append(fresh, w.board.postings...)
}

func (w *wdWorld) remove(gone ...wdPosting) {
	w.board.postings = slices.DeleteFunc(w.board.postings, func(p wdPosting) bool { return slices.Contains(gone, p) })
}

// The first run with searches: the board has grown to 500 postings and one
// internship has closed. The closed one is retired; the live ones are kept
// and seen, including the one no search term can find.
func TestWorkdayFirstSearchRunAfterWholeBoardReads(t *testing.T) {
	w := newWdWorld(t)
	w.grow(470)
	w.remove(wdCoop)
	sum := w.run(false)
	if len(sum.Failures) != 0 || sum.JobsDeactivated != 1 {
		t.Fatalf("failures %v, %d retired; want the closed co-op retired", sum.Failures, sum.JobsDeactivated)
	}
	if got, want := w.active(), []string{wdInternD.title, wdYearAt.title, wdInternA.title}; !slices.Equal(got, want) {
		t.Fatalf("active %q, want %q", got, want)
	}
	for _, title := range w.active() {
		if !w.seenToday(title) {
			t.Errorf("%q was not seen by the search run", title)
		}
	}
	// Four searches (the "intern" one takes two pages), one request each
	// for the two stored postings the searches did not return, and the
	// details of the three kept.
	if lists, details := w.board.count(); lists != 7 || details != 3 {
		t.Fatalf("%d list and %d detail requests: %v", lists, details, w.board.requests)
	}
	// The run after it changes nothing and asks no more than the searches.
	if sum = w.run(false); sum.JobsDeactivated != 0 || len(w.active()) != 3 {
		t.Fatalf("second run retired %d", sum.JobsDeactivated)
	}
}

// A board read to its fortieth posting retired the internships past it.
// Here they are at positions 473 to 479 and stay.
func TestWorkdayInternshipsPastTheFortiethPostingAreNotRetired(t *testing.T) {
	w := newWdWorld(t)
	w.grow(470)
	for range 3 {
		if sum := w.run(false); sum.JobsDeactivated != 0 || !slices.Equal(w.active(), wdAllFour) {
			t.Fatalf("retired %d, active %q", sum.JobsDeactivated, w.active())
		}
	}
}

// Searches that suddenly return nothing, on a board with stored listings,
// retire nothing: not on the first run, not on the third, not on the fifth.
// When the search works again the jobs are simply seen again.
func TestWorkdaySearchThatSuddenlyReturnsNothingRetiresNothing(t *testing.T) {
	w := newWdWorld(t)
	w.grow(470)
	w.board.deaf = func(string) bool { return true }
	for run := 1; run <= 5; run++ {
		sum := w.run(false)
		if sum.JobsDeactivated != 0 || !slices.Equal(w.active(), wdAllFour) {
			t.Fatalf("run %d of empty searches retired %d; active %q", run, sum.JobsDeactivated, w.active())
		}
		if len(sum.Failures) != 0 {
			t.Fatalf("run %d: %v", run, sum.Failures)
		}
	}
	w.board.deaf = nil
	if sum := w.run(false); sum.JobsDeactivated != 0 || !w.seenToday(wdInternA.title) || !w.seenToday(wdYearAt.title) {
		t.Fatalf("after the search came back: retired %d", sum.JobsDeactivated)
	}
}

// Only the internship searches return nothing; asking for a posting by its
// number still works. Every stored job is found that way and kept.
func TestWorkdayBrokenInternshipSearchKeepsListedJobs(t *testing.T) {
	w := newWdWorld(t)
	w.grow(470)
	w.board.deaf = func(search string) bool { return slices.Contains(workdaySearchTerms, search) }
	for run := 1; run <= 4; run++ {
		sum := w.run(false)
		if sum.JobsDeactivated != 0 || !slices.Equal(w.active(), wdAllFour) || !w.seenToday(wdCoop.title) {
			t.Fatalf("run %d retired %d; active %q", run, sum.JobsDeactivated, w.active())
		}
	}
}

// A board whose internships have all closed empties like any board that
// lists nothing: no retirement on the first and second run, all on the third.
func TestWorkdayAllInternshipsClosedWaitsThreeRuns(t *testing.T) {
	w := newWdWorld(t)
	w.grow(470)
	w.remove(wdInternA, wdYearAt, wdCoop, wdInternD)
	for run := 1; run <= 2; run++ {
		if sum := w.run(false); sum.JobsDeactivated != 0 || len(sum.SuspectedBlocks) != 0 {
			t.Fatalf("run %d retired %d (suspected blocks %v)", run, sum.JobsDeactivated, sum.SuspectedBlocks)
		}
	}
	if sum := w.run(false); sum.JobsDeactivated != 4 || len(w.active()) != 0 {
		t.Fatalf("third run retired %d, active %q; want all four retired", sum.JobsDeactivated, w.active())
	}
}

// A refused or throttled read is a failed run: nothing is retired, although
// one internship has closed. The next run that is answered retires it.
func TestWorkdayRefusedSearchRunRetiresNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		from   int // first refused request of the run
	}{
		{"429 on the first request", 429, 1},
		{"429 on a later page", 429, 2},
		{"429 while asking for a stored posting", 429, 6},
		{"403 while asking for a stored posting", 403, 6},
		{"429 on a detail", 429, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWdWorld(t)
			w.grow(470)
			w.remove(wdCoop)
			w.board.refuse = func(n int, _ string) int {
				if n >= tc.from {
					return tc.status
				}
				return 0
			}
			sum := w.run(false)
			if len(sum.Failures) != 1 || sum.JobsDeactivated != 0 || !slices.Equal(w.active(), wdAllFour) {
				t.Fatalf("failures %v, retired %d, active %q; want a failed run that retires nothing", sum.Failures, sum.JobsDeactivated, w.active())
			}
			if len(w.board.requests) < tc.from {
				t.Fatalf("only %d requests were made: %v", len(w.board.requests), w.board.requests)
			}
			w.board.refuse = nil
			if sum = w.run(false); sum.JobsDeactivated != 1 || len(w.active()) != 3 {
				t.Fatalf("answered run retired %d, active %q", sum.JobsDeactivated, w.active())
			}
		})
	}
}

// On a tenant where a requisition number finds nothing, a closed posting
// cannot be told from a listed one, so it stays until the last-seen sweep.
func TestWorkdayUntestedRequisitionSearchRetiresNothing(t *testing.T) {
	w := newWdWorld(t)
	w.grow(470)
	w.remove(wdCoop)
	w.board.deaf = func(search string) bool { return strings.HasPrefix(search, "JR") }
	for run := 1; run <= 4; run++ {
		if sum := w.run(false); sum.JobsDeactivated != 0 || len(w.active()) != 4 {
			t.Fatalf("run %d retired %d", run, sum.JobsDeactivated)
		}
	}
	if w.seenToday(wdCoop.title) {
		t.Fatal("the closed posting counts as seen")
	}
}

// A posting that is still listed but whose title is no longer an internship
// is retired, as on a board read whole. The search does not return it; it
// is found by its requisition number.
func TestWorkdayRenamedPostingIsRetired(t *testing.T) {
	w := newWdWorld(t)
	w.grow(470)
	for i, p := range w.board.postings {
		if p == wdInternA {
			w.board.postings[i].slug, w.board.postings[i].title = p.title, "Software Engineer"
		}
	}
	sum := w.run(false)
	if got, want := w.active(), []string{wdInternD.title, wdYearAt.title, wdCoop.title}; sum.JobsDeactivated != 1 || !slices.Equal(got, want) {
		t.Fatalf("retired %d, active %q; want only the renamed posting retired", sum.JobsDeactivated, got)
	}
}

// The same apply link stored twice is asked for once.
func TestWorkdayAsksOncePerPosting(t *testing.T) {
	board := wdWith(100, nil)
	ctx, _ := wdCtx(board)
	closed := wdApplyURL(wdCoop)
	known := model.NewKnownPostings([]string{closed, closed})
	if _, err := Fetch(model.WithKnownPostings(ctx, known), "workday", wdToken); err != nil || !known.Gone(closed) {
		t.Fatalf("gone %v, %v", known.Gone(closed), err)
	}
	n := 0
	for _, r := range board.requests {
		if strings.HasPrefix(r, wdCoop.req+" ") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("asked %d times: %v", n, board.requests)
	}
}

// edit changes one posting of the board in place.
func (w *wdWorld) edit(was wdPosting, change func(*wdPosting)) {
	w.t.Helper()
	for i, p := range w.board.postings {
		if p == was {
			change(&w.board.postings[i])
			return
		}
	}
	w.t.Fatalf("no posting %q", was.title)
}

func (w *wdWorld) jobsWithReq(req string) (out []*state.Job) {
	for _, j := range w.st.Jobs {
		if strings.Contains(j.ApplyURL, "_"+req) {
			out = append(out, j)
		}
	}
	return out
}

// An employer edits a posting's title or its location. Both are part of
// the posting's path, so the stored link no longer matches any posting, but
// the requisition is the same and still listed. The job stays active, takes
// the new link, and there is one record of it. The title searches are made
// to miss the edited posting, so only the requisition request finds it.
func TestWorkdayEditedPostingIsTheSameJob(t *testing.T) {
	for name, change := range map[string]func(*wdPosting){
		"title":    func(p *wdPosting) { p.title = "Platform Engineering Intern" },
		"location": func(p *wdPosting) { p.place = "Remote" },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWdWorld(t)
			w.grow(470)
			before := wdApplyURL(wdInternA)
			w.edit(wdInternA, change)
			w.board.deaf = func(search string) bool { return slices.Contains(workdaySearchTerms, search) }
			for run := 1; run <= 3; run++ {
				sum := w.run(false)
				jobs := w.jobsWithReq(wdInternA.req)
				if sum.JobsDeactivated != 0 || len(sum.Failures) != 0 || len(jobs) != 1 {
					t.Fatalf("run %d: retired %d, failures %v, %d records of the posting; want one record and nothing retired", run, sum.JobsDeactivated, sum.Failures, len(jobs))
				}
				if j := jobs[0]; !j.IsActive || j.ApplyURL == before || !strings.HasPrefix(j.LastSeenAt, w.day.Add(-24*time.Hour).Format("2006-01-02")) {
					t.Fatalf("run %d: active %v, link %s, last seen %s; want the job active, seen today, with its new link", run, j.IsActive, j.ApplyURL, j.LastSeenAt)
				}
				if len(w.active()) != 4 {
					t.Fatalf("run %d: active %q", run, w.active())
				}
			}
		})
	}
}

// A requisition posted twice ("..._JR90004" and "..._JR90004-1"): the second
// posting closes and the first stays open. Only the second is retired.
func TestWorkdayClosedCopyOfAnOpenRequisition(t *testing.T) {
	w := newWdWorld(t)
	second := wdPosting{title: "Data Engineering Intern", req: wdInternD.req, copy: "-1", place: "Remote"}
	w.board.postings = append([]wdPosting{second}, w.board.postings...)
	w.run(true)
	if len(w.jobsWithReq(wdInternD.req)) != 2 || len(w.active()) != 5 {
		t.Fatalf("stored %q, want both postings of the requisition", w.active())
	}
	w.grow(470)
	w.remove(second)
	sum := w.run(false)
	if sum.JobsDeactivated != 1 || !slices.Equal(w.active(), wdAllFour) {
		t.Fatalf("retired %d, active %q; want only the closed second posting retired", sum.JobsDeactivated, w.active())
	}
	for _, j := range w.jobsWithReq(wdInternD.req) {
		if j.IsActive == strings.HasSuffix(j.ApplyURL, "-1") {
			t.Fatalf("%s active=%v", j.ApplyURL, j.IsActive)
		}
	}
}

// The same edit when the stored record carries an id the board does not
// give any more (records imported from an old dump do): the listed posting
// is stored under its own id and the old record is retired in the same run.
// One active record of the posting, before and after.
func TestWorkdayEditedPostingWithAnOldID(t *testing.T) {
	w := newWdWorld(t)
	w.grow(470)
	for _, j := range w.jobsWithReq(wdInternA.req) {
		j.ExternalJobID, j.Fingerprint = "dump:1", "legacy-fingerprint"
	}
	w.edit(wdInternA, func(p *wdPosting) { p.place = "Remote" })
	w.board.deaf = func(search string) bool { return slices.Contains(workdaySearchTerms, search) }
	for run := 1; run <= 2; run++ {
		w.run(false)
		var active []*state.Job
		for _, j := range w.jobsWithReq(wdInternA.req) {
			if j.IsActive {
				active = append(active, j)
			}
		}
		if len(active) != 1 || !strings.Contains(active[0].ApplyURL, "/job/Remote/") || len(w.active()) != 4 {
			t.Fatalf("run %d: %d active records of the posting, active %q; want one, with the new link", run, len(active), w.active())
		}
	}
}

// What a longer read risks. A board that refuses at the same point of every
// run (here the second page of "co-op") fails every run. A failed run
// retires nothing, and it refreshes nothing: after 14 days the last-seen
// sweep ends the board's listings, live as they are. When the board answers
// again the ones a search can find come back; the one no search word finds
// does not, because it is no longer among the stored active postings that
// are asked for by number. This is why the searches whose results are in no
// known order are cut after a few pages.
func TestWorkdayBoardRefusedAtTheSamePageEveryRun(t *testing.T) {
	w := newWdWorldWith(t, "  - name: Other\n    slug: other\n    ats: greenhouse\n    board_token: other\n    careers_url: https://boards.greenhouse.io/other\n",
		func(ctx context.Context, ats, token string) ([]model.NormalizedJob, error) {
			if ats != "workday" {
				return nil, nil // a company whose runs succeed, so the pipeline is not taken for down
			}
			return Fetch(ctx, ats, token)
		})
	w.grow(60)
	for i := range w.board.postings {
		w.board.postings[i].body += " co-op program"
	}
	w.board.refuse = func(int, string) int {
		if w.board.requests[len(w.board.requests)-1] == "co-op 20" {
			return 429
		}
		return 0
	}
	for day := 1; day <= 14; day++ {
		sum := w.run(false)
		if len(sum.Failures) != 1 || sum.JobsDeactivated != 0 || sum.LastSeenDeactivated != 0 || !slices.Equal(w.active(), wdAllFour) {
			t.Fatalf("day %d: failures %v, retired %d, swept %d, active %q; want a failed run and the four listings", day, sum.Failures, sum.JobsDeactivated, sum.LastSeenDeactivated, w.active())
		}
	}
	if sum := w.run(false); sum.LastSeenDeactivated != 4 || len(w.active()) != 0 {
		t.Fatalf("day 15: swept %d, active %q; want the sweep to end all four", sum.LastSeenDeactivated, w.active())
	}
	w.board.refuse = nil
	sum := w.run(false)
	if got := w.active(); len(sum.Failures) != 0 || len(got) != 3 || slices.Contains(got, wdYearAt.title) {
		t.Fatalf("answered run: failures %v, active %q; want the three a search finds", sum.Failures, got)
	}
}
