package ingest

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/dnexdev/openintern/internal/model"
	"github.com/dnexdev/openintern/internal/registry"
	"github.com/dnexdev/openintern/internal/state"
)

const searchedBoard = "https://acme.wd1.myworkdayjobs.com/Careers/job/Toronto/"

func searchedJob(id string) model.NormalizedJob {
	return model.NormalizedJob{ExternalID: id, Title: "Software Engineer Intern (Summer 2027)",
		ApplyURL: searchedBoard + "Intern_" + id, Description: "Software engineering internship, React."}
}

func searchedRow(id string) ExistingJob {
	return ExistingJob{ID: "job-" + id, ExternalJobID: id, ApplyURL: searchedBoard + "Intern_" + id, IsActive: true,
		Fingerprint: "fp-" + id, FirstSeenAt: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
}

func searchedPlan(known *model.KnownPostings, priorEmpty int, raw []model.NormalizedJob, rows ...ExistingJob) CompanyRunPlan {
	return PlanCompanyRun(PlanInput{
		Company: PlanCompany{ID: "c1", Slug: "acme", ATS: model.Workday}, Raw: raw, Existing: rows, PriorEmptyRuns: priorEmpty,
		Now: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC), Known: known,
		CheckApplyURL: func(string, string) registry.ApplyCheck { return registry.ApplyCheck{OK: true} },
	})
}

func searchedKnown(searched bool, gone ...string) *model.KnownPostings {
	k := model.NewKnownPostings(nil)
	if searched {
		k.MarkSearched()
	}
	for _, id := range gone {
		k.MarkGone(searchedBoard + "Intern_" + id)
	}
	return k
}

// The rule that decides listings on a searched board: a stored job the
// results do not hold is retired only when the adapter asked the board for
// it and the board no longer lists it. Whatever else the run looks like
// (results or none, any number of empty runs before it), a job nobody asked
// about stays.
func TestSearchedBoardRetiresOnlyWhatTheBoardWasAskedAbout(t *testing.T) {
	a, b := searchedRow("A"), searchedRow("B")
	for _, raw := range [][]model.NormalizedJob{nil, {searchedJob("C")}, {searchedJob("B")}} {
		for prior := 0; prior <= 5; prior++ {
			plan := searchedPlan(searchedKnown(true), prior, raw, a, b)
			if len(plan.RetireIDs) != 0 {
				t.Errorf("%d results, %d empty runs before: retired %v though the board was asked about none", len(raw), prior, plan.RetireIDs)
			}
		}
	}

	// Asked about and no longer listed, on a read that returned other
	// internships: retired at once.
	plan := searchedPlan(searchedKnown(true, "A"), 0, []model.NormalizedJob{searchedJob("C")}, a, b)
	if !slices.Equal(plan.RetireIDs, []string{"job-A"}) {
		t.Errorf("retired %v, want only the job the board no longer lists", plan.RetireIDs)
	}

	// The same on a read that returned no internship at all waits like any
	// empty board: nothing on the first and second such run, then the jobs
	// the board was asked about, and still not the others.
	for prior, want := range [][]string{{}, {}, {"job-A"}, {"job-A"}} {
		plan := searchedPlan(searchedKnown(true, "A"), prior, nil, a, b)
		if !slices.Equal(plan.RetireIDs, want) {
			t.Errorf("no results, %d empty runs before: retired %v, want %v", prior, plan.RetireIDs, want)
		}
	}

	// A board read whole is judged as before: missing means gone.
	for _, known := range []*model.KnownPostings{nil, searchedKnown(false), searchedKnown(false, "A")} {
		plan := searchedPlan(known, 0, []model.NormalizedJob{searchedJob("C")}, a, b)
		if !slices.Equal(plan.RetireIDs, []string{"job-A", "job-B"}) {
			t.Errorf("whole board: retired %v, want both missing jobs", plan.RetireIDs)
		}
	}
}

// A posting still listed is judged as on any board, searched or not.
func TestSearchedBoardJudgesListedPostings(t *testing.T) {
	a, b, c := searchedRow("A"), searchedRow("B"), searchedRow("C")
	kept := searchedJob("A")
	renamed := searchedJob("B")
	renamed.Title, renamed.Description = "Software Engineer", ""
	unread := searchedJob("C")
	unread.Description = ""
	plan := searchedPlan(searchedKnown(true), 0, []model.NormalizedJob{kept, renamed, unread}, a, b, c)
	if !slices.Equal(plan.RetireIDs, []string{"job-B"}) {
		t.Errorf("retired %v, want only the posting whose title is no longer an internship", plan.RetireIDs)
	}
	if len(plan.Upserts) != 2 {
		t.Errorf("%d upserts, want the two postings that still classify", len(plan.Upserts))
	}
}

// A stored record whose posting is listed again under another id is the old
// copy and goes when the new copy is kept or the classifier rejects it. If
// the new copy cannot be classified (its details failed to load), the old
// record stays.
func TestSearchedBoardPostingUnderAnotherID(t *testing.T) {
	old := searchedRow("A")
	again := searchedJob("A")
	again.ExternalID = "/job/Toronto/Intern_A"
	plan := searchedPlan(searchedKnown(true), 0, []model.NormalizedJob{again}, old)
	if !slices.Equal(plan.RetireIDs, []string{"job-A"}) || len(plan.Upserts) != 1 {
		t.Errorf("retired %v with %d upserts, want the old copy retired and the new one stored", plan.RetireIDs, len(plan.Upserts))
	}
	again.Title, again.Description = "Engineering Intern", ""
	plan = searchedPlan(searchedKnown(true), 0, []model.NormalizedJob{again}, old)
	if len(plan.RetireIDs) != 0 {
		t.Errorf("retired %v though the posting is listed and its details did not load", plan.RetireIDs)
	}
	// Listed under its path because its title is no longer an internship:
	// the adapter loads no details for such a title.
	again.Title = "Software Engineer"
	plan = searchedPlan(searchedKnown(true), 0, []model.NormalizedJob{again}, old)
	if !slices.Equal(plan.RetireIDs, []string{"job-A"}) || len(plan.Upserts) != 0 {
		t.Errorf("retired %v, want the job whose posting is no longer an internship", plan.RetireIDs)
	}
}

func searchedRegistry(t *testing.T) *registry.Registry {
	t.Helper()
	reg, err := registry.Load(fstest.MapFS{
		"companies/all.yaml": {Data: []byte("companies:\n" +
			"  - name: Acme\n    slug: acme\n    ats: workday\n    board_token: acme|wd1|Careers\n    careers_url: https://acme.wd1.myworkdayjobs.com/Careers\n" +
			"    extra_board_tokens:\n      - acme|wd1|Students\n" +
			"  - name: Other\n    slug: other\n    ats: workday\n    board_token: other|wd5|Jobs\n    careers_url: https://other.wd5.myworkdayjobs.com/Jobs\n")},
		"curated/tier-1.yaml": {Data: []byte("slugs:\n  - other\n")},
		"apply-hosts.tsv":     {Data: []byte("company\thost\tpath_prefix\tadded\tnote\n")},
		"company-aliases.tsv": {Data: []byte("old_slug\tnew_slug\tdate\tnote\n")},
		"job-aliases.tsv":     {Data: []byte("old_job_id\tnew_job_id\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// Run hands every board's adapter the apply links of the company's active
// jobs, and nobody else's, and retires by what the adapter answered.
func TestRunTellsTheAdapterWhatIsStored(t *testing.T) {
	reg := searchedRegistry(t)
	st := state.New()
	id := 0
	newID := func() string { id++; return fmt.Sprintf("%08x-0000-4000-8000-000000000000", id) }
	day := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	board := map[string][]model.NormalizedJob{
		"acme|wd1|Careers":  {searchedJob("A"), searchedJob("B"), searchedJob("C")},
		"acme|wd1|Students": {searchedJob("D")},
		"other|wd5|Jobs":    {searchedJob("X")},
	}
	told := map[string][]string{}
	storedIDs := map[string]string{}
	answer := func(*model.KnownPostings) {}
	var mu sync.Mutex // companies are fetched side by side
	fetcher := func(ctx context.Context, _, token string) ([]model.NormalizedJob, error) {
		mu.Lock()
		defer mu.Unlock()
		known := model.KnownPostingsFrom(ctx)
		told[token] = slices.Sorted(slices.Values(known.ApplyURLs()))
		storedIDs[token] = ""
		for _, id := range []string{"A", "B", "C", "D", "X"} {
			if known.Stored(id, "") {
				storedIDs[token] += id
			}
		}
		if token == "acme|wd1|Careers" {
			answer(known)
		}
		return board[token], nil
	}
	run := func() Summary {
		t.Helper()
		sum, err := Run(context.Background(), st, Options{Fetch: fetcher, Registry: reg, Now: day, NewID: newID})
		if err != nil {
			t.Fatal(err)
		}
		day = day.Add(24 * time.Hour)
		return sum
	}
	active := func() (out []string) {
		for _, j := range st.Jobs {
			if j.IsActive {
				out = append(out, j.ExternalJobID)
			}
		}
		slices.Sort(out)
		return out
	}

	run()
	if got := told["acme|wd1|Careers"]; len(got) != 0 {
		t.Fatalf("first run: told %v, want nothing stored yet", got)
	}

	// Day 2: the searched board returns only C. A was asked for and is not
	// listed; B was not asked about.
	board["acme|wd1|Careers"] = []model.NormalizedJob{searchedJob("C")}
	answer = func(k *model.KnownPostings) {
		k.MarkSearched()
		k.MarkGone(searchedJob("A").ApplyURL)
	}
	sum := run()
	want := []string{searchedJob("A").ApplyURL, searchedJob("B").ApplyURL, searchedJob("C").ApplyURL, searchedJob("D").ApplyURL}
	for _, token := range []string{"acme|wd1|Careers", "acme|wd1|Students"} {
		if !slices.Equal(told[token], want) {
			t.Errorf("%s was told %v, want the company's four active links", token, told[token])
		}
	}
	if got := told["other|wd5|Jobs"]; !slices.Equal(got, []string{searchedJob("X").ApplyURL}) {
		t.Errorf("other company was told %v, want its own link only", got)
	}
	if got := active(); !slices.Equal(got, []string{"B", "C", "D", "X"}) || sum.JobsDeactivated != 1 {
		t.Fatalf("active %v after %d retirements, want A retired and B kept", got, sum.JobsDeactivated)
	}
	// The ids of the same jobs went with the links.
	if storedIDs["acme|wd1|Careers"] != "ABCD" || storedIDs["acme|wd1|Students"] != "ABCD" || storedIDs["other|wd5|Jobs"] != "X" {
		t.Errorf("adapters were told of the stored ids %v, want each company's active jobs", storedIDs)
	}

	// Day 3: the same read again. A retired job is not asked about again.
	answer = func(k *model.KnownPostings) { k.MarkSearched() }
	sum = run()
	if got := told["acme|wd1|Careers"]; slices.Contains(got, searchedJob("A").ApplyURL) || len(got) != 3 {
		t.Errorf("told %v, want the three links still active", got)
	}
	if storedIDs["acme|wd1|Careers"] != "BCD" {
		t.Errorf("adapter was told of the stored ids %q, want the retired job left out", storedIDs["acme|wd1|Careers"])
	}
	if got := active(); !slices.Equal(got, []string{"B", "C", "D", "X"}) || sum.JobsDeactivated != 0 {
		t.Fatalf("active %v after %d retirements, want no change", got, sum.JobsDeactivated)
	}
}

// The adapter found a stored posting under a new link (its title or its
// location was edited). With the same id the job is updated in place. An
// old record under another id goes once the listed copy is kept, so there
// is neither a closed live job nor two records of it for long.
func TestSearchedBoardPostingUnderANewLink(t *testing.T) {
	old := searchedRow("A")
	edited := searchedJob("A")
	edited.ApplyURL = searchedBoard + "Platform-Intern_A"
	known := func() *model.KnownPostings {
		k := searchedKnown(true)
		k.MarkListedAt(old.ApplyURL, edited.ApplyURL)
		return k
	}

	plan := searchedPlan(known(), 0, []model.NormalizedJob{edited}, old)
	if len(plan.RetireIDs) != 0 || len(plan.Upserts) != 1 || plan.Upserts[0].ApplyURL != edited.ApplyURL {
		t.Fatalf("same id: retired %v, upserts %+v; want the job kept with its new link", plan.RetireIDs, plan.Upserts)
	}

	legacy := old
	legacy.ExternalJobID, legacy.Fingerprint = "dump:1", "fp-legacy"
	plan = searchedPlan(known(), 0, []model.NormalizedJob{edited}, legacy)
	if !slices.Equal(plan.RetireIDs, []string{"job-A"}) || len(plan.Upserts) != 1 {
		t.Fatalf("other id: retired %v with %d upserts; want the old record retired and the listed copy stored", plan.RetireIDs, len(plan.Upserts))
	}

	// The listed copy could not be read: the old record is all there is.
	title := edited.Title
	edited.Title, edited.Description = "Engineering Intern", ""
	plan = searchedPlan(known(), 0, []model.NormalizedJob{edited}, legacy)
	if len(plan.RetireIDs) != 0 {
		t.Fatalf("retired %v though the listed copy's details did not load", plan.RetireIDs)
	}

	// Without the adapter's word the two links are two postings.
	edited.Title, edited.Description = title, searchedJob("A").Description
	plan = searchedPlan(searchedKnown(true), 0, []model.NormalizedJob{edited}, legacy)
	if len(plan.RetireIDs) != 0 {
		t.Fatalf("retired %v on a link nobody tied to the stored one", plan.RetireIDs)
	}
}
