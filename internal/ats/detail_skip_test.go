package ats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/dnexdev/openintern/internal/classify"
	"github.com/dnexdev/openintern/internal/fetch"
	"github.com/dnexdev/openintern/internal/ingest"
	"github.com/dnexdev/openintern/internal/model"
	"github.com/dnexdev/openintern/internal/registry"
	"github.com/dnexdev/openintern/internal/state"
)

// detailBoard is a made-up SmartRecruiters or Rippling board: posting i has
// id "p<i>", uuid "u<i>" and titles[i] (no name at all when that is empty).
// A detail repeats the list fields and adds a description, a date and, for
// SmartRecruiters, an apply link. The board records which details were
// asked for.
type detailBoard struct {
	ats    string
	titles []string
	// detailStatus answers a posting's detail with this HTTP status
	// instead; -1 is a transport timeout.
	detailStatus map[int]int
	// dropOffset drops the connection on every request for the list page
	// at that offset (SmartRecruiters pages are 100 postings).
	dropOffset string
	// cutList sends half of the list body.
	cutList  bool
	onList   func()
	onDetail func()

	mu      sync.Mutex
	lists   int
	details []int
}

func (b *detailBoard) RoundTrip(req *http.Request) (*http.Response, error) {
	path := req.URL.Path
	status, body := 200, ""
	if strings.HasSuffix(path, "/postings") || strings.HasSuffix(path, "/jobs") {
		b.mu.Lock()
		b.lists++
		b.mu.Unlock()
		if b.onList != nil {
			b.onList()
		}
		offset := req.URL.Query().Get("offset")
		if b.dropOffset != "" && offset == b.dropOffset {
			return nil, io.ErrUnexpectedEOF
		}
		from, to := 0, len(b.titles)
		if b.ats == "smartrecruiters" {
			from, _ = strconv.Atoi(offset)
			to = min(from+100, len(b.titles))
		}
		var items []string
		for i := from; i < to; i++ {
			if b.ats == "smartrecruiters" {
				items = append(items, fmt.Sprintf(`{"id":"p%d","uuid":"u%d","name":%s,"location":{"city":"Toronto","country":"ca"}}`, i, i, jsonTitle(b.titles[i])))
			} else {
				items = append(items, fmt.Sprintf(`{"uuid":"u%d","name":%s,"url":"https://ats.rippling.com/acme/jobs/u%d"}`, i, jsonTitle(b.titles[i]), i))
			}
		}
		body = "[" + strings.Join(items, ",") + "]"
		if b.ats == "smartrecruiters" {
			body = `{"content":` + body + `}`
		}
		if b.cutList {
			body = body[:len(body)/2]
		}
	} else {
		i, _ := strconv.Atoi(path[strings.LastIndex(path, "/")+2:])
		b.mu.Lock()
		b.details = append(b.details, i)
		b.mu.Unlock()
		if b.onDetail != nil {
			b.onDetail()
		}
		// Like a real transport, no answer for a request cancelled in flight.
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		title := b.titles[i]
		if title == "" {
			title = "Compiler Intern"
		}
		if s, ok := b.detailStatus[i]; ok {
			if s < 0 {
				return nil, context.DeadlineExceeded
			}
			status = s
		} else if b.ats == "smartrecruiters" {
			body = fmt.Sprintf(`{"id":"p%d","uuid":"u%d","name":%s,"applyUrl":"https://jobs.smartrecruiters.com/oneclick-ui/p%d","releasedDate":"2026-12-01T00:00:00.000Z","jobAd":{"sections":{"jobDescription":{"text":"Build compilers."}}}}`, i, i, jsonTitle(title), i)
		} else {
			body = fmt.Sprintf(`{"uuid":"u%d","name":%s,"createdOn":"2026-12-01T00:00:00Z","description":{"role":"Build compilers."}}`, i, jsonTitle(title))
		}
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func jsonTitle(title string) string {
	if title == "" {
		return "null"
	}
	b, _ := json.Marshal(title)
	return string(b)
}

// asked is the postings whose detail was requested, in order, one entry
// per request.
func (b *detailBoard) asked() []int {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := append([]int{}, b.details...)
	sort.Ints(out)
	return out
}

func (b *detailBoard) fetch(ctx context.Context) ([]model.NormalizedJob, error) {
	return Fetch(fetch.WithRoundTripper(ctx, b), b.ats, "acme")
}

var detailATS = []string{"smartrecruiters", "rippling"}

func TestSkipsDetailsOfRejectedTitles(t *testing.T) {
	titles := []string{
		"Software Engineering Intern",
		"Senior Staff Engineer",
		"Account Executive",
		"Data Science Co-op",
		// An internship word does not make a title pass.
		"Senior Software Engineering Intern Manager",
		// Internships that pass the title gate and name no role: rejected
		// whatever the description says.
		"Planner Intern",
		"Marine and Shipping Intern",
		"Construction Inspection Internship",
		// A generic title: its description decides, so it is read.
		"Engineering Intern",
	}
	var passing, pastGate []int
	for i, title := range titles {
		if !classify.TitleRejected(title) {
			passing = append(passing, i)
		}
		if classify.PassesInternshipTitleGate(title) {
			pastGate = append(pastGate, i)
		}
	}
	if !reflect.DeepEqual(passing, []int{0, 3, 8}) || !reflect.DeepEqual(pastGate, []int{0, 3, 5, 6, 7, 8}) {
		t.Fatalf("titles the classifier may keep: %v, want 0, 3 and 8; past the gate: %v, want 0, 3 and 5 to 8", passing, pastGate)
	}
	for _, ats := range detailATS {
		t.Run(ats, func(t *testing.T) {
			board := &detailBoard{ats: ats, titles: titles}
			jobs, err := board.fetch(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if got := board.asked(); !reflect.DeepEqual(got, passing) {
				t.Fatalf("detail requests for postings %v, want only %v", got, passing)
			}
			if len(jobs) != len(titles) {
				t.Fatalf("%d jobs, want %d (rejected titles still count as fetched)", len(jobs), len(titles))
			}
			for i, j := range jobs {
				wantDesc := ""
				if !classify.TitleRejected(titles[i]) {
					wantDesc = "Build compilers."
				}
				if j.Title != titles[i] || j.Description != wantDesc {
					t.Errorf("job %d = %q %q, want %q %q", i, j.Title, j.Description, titles[i], wantDesc)
				}
			}

			// With every detail loaded, as before: the same postings under
			// the same ids, and the kept ones equal in every field.
			every := &detailBoard{ats: ats, titles: titles}
			all, err := Fetch(withAllDetails(fetch.WithRoundTripper(context.Background(), every)), ats, "acme")
			if err != nil {
				t.Fatal(err)
			}
			if got := every.asked(); len(got) != len(titles) || len(all) != len(titles) {
				t.Fatalf("with the switch on: detail requests %v and %d jobs, want %d of each", got, len(all), len(titles))
			}
			for i := range all {
				if all[i].ExternalID != jobs[i].ExternalID || jobs[i].ExternalID != "u"+strconv.Itoa(i) {
					t.Errorf("job %d id: %q with every detail, %q without", i, all[i].ExternalID, jobs[i].ExternalID)
				}
				if !classify.TitleRejected(titles[i]) && !reflect.DeepEqual(all[i], jobs[i]) {
					t.Errorf("kept job %d differs:\n all  %+v\n skip %+v", i, all[i], jobs[i])
				}
			}
			// What a skipped posting loses besides its description: the
			// detail's applyUrl (SmartRecruiters) and its date.
			if ats == "smartrecruiters" && (jobs[1].ApplyURL != "https://jobs.smartrecruiters.com/acme/p1" ||
				all[1].ApplyURL != "https://jobs.smartrecruiters.com/oneclick-ui/p1") {
				t.Errorf("rejected job's apply link: %q without its detail, %q with", jobs[1].ApplyURL, all[1].ApplyURL)
			}
			if jobs[1].PostedAt != nil || all[1].PostedAt == nil {
				t.Errorf("rejected job's date: %v without its detail, %v with", jobs[1].PostedAt, all[1].PostedAt)
			}
		})
	}
}

// A list entry without a title says nothing about the posting, so its
// detail is still loaded.
func TestUntitledListEntryKeepsItsDetailRequest(t *testing.T) {
	for _, ats := range detailATS {
		t.Run(ats, func(t *testing.T) {
			board := &detailBoard{ats: ats, titles: []string{"", "Account Executive"}}
			jobs, err := board.fetch(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if got := board.asked(); !reflect.DeepEqual(got, []int{0}) {
				t.Fatalf("detail requests %v, want the untitled posting only", got)
			}
			if len(jobs) != 2 || jobs[0].Title != "Compiler Intern" || jobs[0].Description != "Build compilers." {
				t.Errorf("jobs %+v, want the untitled posting with its detail's title and description", jobs)
			}
		})
	}
}

// A detail that fails or times out leaves the list posting without a
// description. The plan counts such a posting as unverified and keeps the
// stored job (internal/ingest, TestSkippedDetailsAndRetirement).
func TestFailedDetailKeepsTheListPosting(t *testing.T) {
	for _, ats := range detailATS {
		for name, status := range map[string]int{"not found": 404, "server error": 500, "timeout": -1} {
			t.Run(ats+"/"+name, func(t *testing.T) {
				t.Parallel()
				board := &detailBoard{ats: ats, titles: []string{"Software Engineering Intern", "Account Executive", "Compiler Engineering Intern"},
					detailStatus: map[int]int{0: status}}
				jobs, err := board.fetch(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if len(jobs) != 3 {
					t.Fatalf("%d jobs, want 3", len(jobs))
				}
				if jobs[0].ExternalID != "u0" || jobs[0].Title != "Software Engineering Intern" || jobs[0].Description != "" {
					t.Errorf("posting with a failed detail = %+v, want the list posting without a description", jobs[0])
				}
				if jobs[2].Description != "Build compilers." {
					t.Errorf("the other internship lost its details: %+v", jobs[2])
				}
			})
		}
	}
}

func TestBrokenListFailsTheBoard(t *testing.T) {
	titles := make([]string, 250)
	for i := range titles {
		titles[i] = "Software Engineering Intern"
	}
	for name, board := range map[string]*detailBoard{
		"smartrecruiters connection dropped on the second page": {ats: "smartrecruiters", titles: titles, dropOffset: "100"},
		"smartrecruiters body cut short":                        {ats: "smartrecruiters", titles: titles, cutList: true},
		"rippling body cut short":                               {ats: "rippling", titles: titles, cutList: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			jobs, err := board.fetch(context.Background())
			if err == nil || len(jobs) != 0 {
				t.Fatalf("%d jobs, err %v: want an error and no partial board", len(jobs), err)
			}
			if got := board.asked(); len(got) != 0 {
				t.Errorf("details asked for on a board whose list failed: %v", got)
			}
		})
	}
}

func TestHugeBoardAsksOnlyForKeptTitles(t *testing.T) {
	titles := make([]string, 10000)
	var passing []int
	for i := range titles {
		titles[i] = "Account Executive " + strconv.Itoa(i)
		if i%22 == 0 {
			titles[i] = "Software Engineering Intern " + strconv.Itoa(i)
			passing = append(passing, i)
		}
	}
	for _, ats := range detailATS {
		t.Run(ats, func(t *testing.T) {
			t.Parallel()
			board := &detailBoard{ats: ats, titles: titles}
			jobs, err := board.fetch(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(jobs) != len(titles) {
				t.Fatalf("%d jobs, want %d", len(jobs), len(titles))
			}
			if got := board.asked(); !reflect.DeepEqual(got, passing) {
				t.Fatalf("%d detail requests, want the %d kept titles", len(got), len(passing))
			}
			for i, j := range jobs {
				if j.ExternalID != "u"+strconv.Itoa(i) {
					t.Fatalf("job %d has id %q: order or ids changed", i, j.ExternalID)
				}
			}
		})
	}
}

func TestBoardOfRejectedTitlesAsksForNoDetails(t *testing.T) {
	for _, ats := range detailATS {
		t.Run(ats, func(t *testing.T) {
			board := &detailBoard{ats: ats, titles: []string{"Account Executive", "Senior Staff Engineer", "Recruiter", "Planner Intern", "Summer Intern"}}
			jobs, err := board.fetch(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(jobs) != 5 || len(board.asked()) != 0 {
				t.Errorf("%d jobs and detail requests %v, want 5 and none", len(jobs), board.asked())
			}
		})
	}
}

// A cancelled run must not hand back a board with details missing: a
// detail request cut off by the cancel fails the board, and so does a
// cancel that lands before the details are decided, even on a board that
// needs none. (A cancel after every answer has arrived may still return
// the board, which is then complete.)
func TestCancelledFetchReturnsNoBoard(t *testing.T) {
	for _, ats := range detailATS {
		for name, titles := range map[string][]string{
			"during a detail":          {"Software Engineering Intern", "Account Executive", "Compiler Engineering Intern"},
			"every title rejected":     {"Account Executive", "Senior Staff Engineer", "Planner Intern"},
			"rejected titles then one": {"Account Executive", "Senior Staff Engineer", "Compiler Engineering Intern"},
		} {
			t.Run(ats+"/"+name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				board := &detailBoard{ats: ats, titles: titles}
				if name == "during a detail" {
					board.onDetail = cancel
				} else {
					board.onList = cancel
				}
				jobs, err := board.fetch(ctx)
				if !errors.Is(err, context.Canceled) || len(jobs) != 0 {
					t.Errorf("%d jobs, err %v: want context.Canceled and no jobs", len(jobs), err)
				}
			})
		}
	}
}

// The skip judges a posting by its list title, so it is only as good as
// "list title = detail title". This checks that on every recorded
// SmartRecruiters and Rippling board in testdata/fixtures, real and
// made-up, and fails if a title the list would skip is one the detail
// would have kept.
func TestRecordedListTitlesAgainstDetailTitles(t *testing.T) {
	files, _ := filepath.Glob("testdata/fixtures/*.json.gz")
	boards := 0
	for _, file := range files {
		fx := loadFixture(t, file)
		if fx.ATS != "smartrecruiters" && fx.ATS != "rippling" {
			continue
		}
		boards++
		real := !strings.HasPrefix(fx.Name, "syn-")
		details := map[string]recorded{}
		var list []map[string]any
		for _, r := range fx.Requests {
			u := strings.SplitN(r.URL, "?", 2)[0]
			if !strings.HasSuffix(u, "/postings") && !strings.HasSuffix(u, "/jobs") {
				if _, seen := details[u]; !seen {
					details[u] = r
				}
				continue
			}
			var page any
			if err := json.Unmarshal([]byte(r.Body), &page); err != nil {
				continue
			}
			if obj, ok := page.(map[string]any); ok {
				page = obj["content"]
			}
			items, _ := page.([]any)
			for _, item := range items {
				if m, ok := item.(map[string]any); ok {
					list = append(list, m)
				}
			}
		}
		var withDetail, named, same, differ, becomesKept, idDiffers int
		for _, p := range list {
			key := "uuid"
			if fx.ATS == "smartrecruiters" {
				key = "id"
			}
			id, _ := p[key].(string)
			var base string
			for u := range details {
				if strings.HasSuffix(u, "/"+id) {
					base = u
				}
			}
			var d map[string]any
			if r, ok := details[base]; !ok || r.Status != 200 || json.Unmarshal([]byte(r.Body), &d) != nil || d == nil {
				continue
			}
			withDetail++
			if lu, du := p["uuid"], d["uuid"]; du != nil && lu != du {
				idDiffers++
			}
			listTitle, _ := p["name"].(string)
			detailTitle, ok := d["name"].(string)
			if !ok {
				continue // merge keeps the list title
			}
			named++
			if listTitle == detailTitle {
				same++
				continue
			}
			differ++
			t.Logf("%s: list %q, detail %q", fx.Name, listTitle, detailTitle)
			if listTitle != "" && classify.TitleRejected(listTitle) && !classify.TitleRejected(detailTitle) {
				becomesKept++
			}
		}
		t.Logf("%s (%s): %d list postings, %d with a recorded detail, %d details carry a title: %d equal, %d differ; rejected list title kept by its detail title: %d; detail uuid unlike the list's: %d",
			fx.Name, fx.ATS, len(list), withDetail, named, same, differ, becomesKept, idDiffers)
		if becomesKept != 0 {
			t.Errorf("%s: %d postings the skip would drop wrongly", fx.Name, becomesKept)
		}
		if real && (differ != 0 || idDiffers != 0 || named != withDetail || withDetail != len(list)) {
			t.Errorf("%s is a real board: every posting should have a detail with the list's title and uuid", fx.Name)
		}
	}
	if boards != 4 {
		t.Errorf("%d SmartRecruiters and Rippling fixtures, want 4: update this count with the fixtures", boards)
	}
}

// On every recorded SmartRecruiters and Rippling board the skip returns the
// same postings under the same ids, and every posting the classifier could
// keep is equal in every field to what loading all details gives.
func TestSkipKeepsRecordedClassifiableJobs(t *testing.T) {
	files, _ := filepath.Glob("testdata/fixtures/*.json.gz")
	for _, file := range files {
		fx := loadFixture(t, file)
		if fx.ATS != "smartrecruiters" && fx.ATS != "rippling" {
			continue
		}
		t.Run(fx.Name, func(t *testing.T) {
			run := func(all bool) ([]model.NormalizedJob, int) {
				rt := &replay{t: t, byKey: map[string][]recorded{}, used: map[string]int{}}
				for _, r := range fx.Requests {
					key := r.Method + " " + r.URL + " "
					rt.byKey[key] = append(rt.byKey[key], r)
				}
				ctx := withoutPacing(fetch.WithRoundTripper(context.Background(), rt))
				if all {
					ctx = withAllDetails(ctx)
				}
				jobs, err := Fetch(ctx, fx.ATS, fx.Token)
				if err != nil {
					t.Fatal(err)
				}
				requests := 0
				for _, n := range rt.used {
					requests += n
				}
				return jobs, requests
			}
			all, allRequests := run(true)
			few, fewRequests := run(false)
			if len(all) != len(few) {
				t.Fatalf("%d postings with every detail, %d without", len(all), len(few))
			}
			kept := 0
			for i := range all {
				if all[i].ExternalID != few[i].ExternalID {
					t.Errorf("posting %d id: %q with every detail, %q without", i, all[i].ExternalID, few[i].ExternalID)
				}
				if classify.TitleRejected(all[i].Title) && classify.TitleRejected(few[i].Title) {
					continue
				}
				kept++
				if !reflect.DeepEqual(all[i], few[i]) {
					t.Errorf("posting %d differs:\n all  %+v\n skip %+v", i, all[i], few[i])
				}
			}
			t.Logf("%s: %d postings, %d the classifier may keep; requests %d with every detail, %d without", fx.Name, len(all), kept, allRequests, fewRequests)
		})
	}
}

// A posting an active stored job stands on keeps its detail request when
// its title passes the gate, even a title rejected for naming no role: the
// job is then retired on what the detail says, or kept when the request
// fails, as before. The posting is known by the id or by the link its list
// entry gives it. A stored posting whose title fails the gate was skipped
// before and still is.
func TestStoredPostingKeepsItsDetailRequest(t *testing.T) {
	titles := []string{"Planner Intern", "Planner Intern", "Summer Intern", "Account Executive", "Software Engineering Intern"}
	for _, ats := range detailATS {
		link := "https://jobs.smartrecruiters.com/acme/p2"
		if ats == "rippling" {
			link = "https://ats.rippling.com/acme/jobs/u2"
		}
		for name, tc := range map[string]struct {
			known *model.KnownPostings
			want  []int
		}{
			"nothing stored":            {nil, []int{4}},
			"stored, none of these":     {model.NewKnownPostings([]string{"https://example.com/other"}, "other", ""), []int{4}},
			"stored by id":              {model.NewKnownPostings(nil, "u1"), []int{1, 4}},
			"stored by link":            {model.NewKnownPostings([]string{link}), []int{2, 4}},
			"stored, title fails gate":  {model.NewKnownPostings(nil, "u3"), []int{4}},
			"every posting stored":      {model.NewKnownPostings([]string{link}, "u0", "u1", "u3", "u4"), []int{0, 1, 2, 4}},
			"only inactive jobs stored": {model.NewKnownPostings(nil), []int{4}},
		} {
			t.Run(ats+"/"+name, func(t *testing.T) {
				board := &detailBoard{ats: ats, titles: titles}
				jobs, err := board.fetch(model.WithKnownPostings(context.Background(), tc.known))
				if err != nil {
					t.Fatal(err)
				}
				if got := board.asked(); !reflect.DeepEqual(got, tc.want) {
					t.Errorf("detail requests for postings %v, want %v", got, tc.want)
				}
				if len(jobs) != len(titles) {
					t.Errorf("%d jobs, want %d", len(jobs), len(titles))
				}
			})
		}
	}
}

// detailWorld runs whole ingests, day after day, with the real
// SmartRecruiters or Rippling adapter against a detailBoard.
type detailWorld struct {
	t     *testing.T
	st    *state.State
	board *detailBoard
	reg   *registry.Registry
	day   time.Time
	ids   int
	// all loads every posting's details, as before any were skipped.
	all bool
}

func newDetailWorld(t *testing.T, ats string, titles []string, all bool) *detailWorld {
	t.Helper()
	careers := "https://jobs.smartrecruiters.com/acme"
	if ats == "rippling" {
		careers = "https://ats.rippling.com/acme/jobs"
	}
	reg, err := registry.Load(fstest.MapFS{
		"companies/all.yaml": {Data: []byte("companies:\n  - name: Acme\n    slug: acme\n    ats: " + ats +
			"\n    board_token: acme\n    careers_url: " + careers + "\n")},
		"curated/tier-1.yaml": {Data: []byte("slugs:\n  - acme\n")},
		"apply-hosts.tsv":     {Data: []byte("company\thost\tpath_prefix\tadded\tnote\n")},
		"company-aliases.tsv": {Data: []byte("old_slug\tnew_slug\tdate\tnote\n")},
		"job-aliases.tsv":     {Data: []byte("old_job_id\tnew_job_id\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &detailWorld{t: t, st: state.New(), reg: reg, all: all, day: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC),
		board: &detailBoard{ats: ats, titles: append([]string(nil), titles...), detailStatus: map[int]int{}}}
}

// run is one daily ingest. It returns the postings whose details were
// asked for and the ids of the jobs active afterwards.
func (w *detailWorld) run() (asked []int, active []string) {
	w.t.Helper()
	w.board.mu.Lock()
	w.board.details = nil
	w.board.mu.Unlock()
	ctx := fetch.WithRoundTripper(context.Background(), w.board)
	if w.all {
		ctx = withAllDetails(ctx)
	}
	_, err := ingest.Run(ctx, w.st, ingest.Options{Fetch: Fetch, Registry: w.reg, Now: w.day,
		NewID: func() string { w.ids++; return fmt.Sprintf("%08x-0000-4000-8000-000000000000", w.ids) }})
	if err != nil {
		w.t.Fatal(err)
	}
	w.day = w.day.Add(24 * time.Hour)
	for _, j := range w.st.Jobs {
		if j.IsActive {
			active = append(active, j.ExternalJobID)
		}
	}
	sort.Strings(active)
	return w.board.asked(), active
}

// Whole ingests over four days on a board whose employer renames stored
// internships. Skipping details must change no listing: day by day the
// active jobs are the ones a run that loads every detail keeps.
//
//   - u1 is renamed to a title rejected for naming no role, and its detail
//     loads: asked for, because a stored job stands on it, and retired.
//   - u2 is renamed likewise and its detail fails that day: asked for and
//     kept as unverified, not retired on its title. It is retired the next
//     day, when the detail loads.
//   - u3 has such a title from the start and is never stored: never asked
//     for.
//   - u5 is renamed to a title that fails the gate: retired without a
//     detail, as before.
//
// Once a job is retired, nothing stored stands on its posting and its
// detail is not asked for again.
func TestRenamedStoredInternshipsAreJudgedOnTheirDetails(t *testing.T) {
	titles := []string{"Software Engineering Intern", "Data Science Intern", "Machine Learning Intern", "Planner Intern", "Account Executive", "Backend Intern"}
	type day struct {
		change func(b *detailBoard)
		asked  []int
		active []string
	}
	days := []day{
		{func(*detailBoard) {}, []int{0, 1, 2, 5}, []string{"u0", "u1", "u2", "u5"}},
		{func(b *detailBoard) {
			b.titles[1], b.titles[2], b.titles[5] = "Planner Intern", "Summer Intern", "Senior Backend Engineer"
			b.detailStatus[2] = 404
		}, []int{0, 1, 2}, []string{"u0", "u2"}},
		{func(b *detailBoard) { delete(b.detailStatus, 2) }, []int{0, 2}, []string{"u0"}},
		{func(*detailBoard) {}, []int{0}, []string{"u0"}},
	}
	for _, ats := range detailATS {
		t.Run(ats, func(t *testing.T) {
			skip, every := newDetailWorld(t, ats, titles, false), newDetailWorld(t, ats, titles, true)
			requests, requestsEvery := 0, 0
			for i, d := range days {
				d.change(skip.board)
				d.change(every.board)
				asked, active := skip.run()
				askedEvery, activeEvery := every.run()
				requests += len(asked)
				requestsEvery += len(askedEvery)
				if !reflect.DeepEqual(asked, d.asked) {
					t.Errorf("day %d: detail requests for postings %v, want %v", i+1, asked, d.asked)
				}
				if !reflect.DeepEqual(active, d.active) {
					t.Errorf("day %d: active jobs %v, want %v", i+1, active, d.active)
				}
				if !reflect.DeepEqual(active, activeEvery) {
					t.Errorf("day %d: active jobs %v, but %v when every detail is loaded", i+1, active, activeEvery)
				}
				if len(askedEvery) != len(titles) {
					t.Errorf("day %d: %d detail requests with every detail loaded, want %d", i+1, len(askedEvery), len(titles))
				}
			}
			t.Logf("%s: %d detail requests over %d days, %d when every detail is loaded", ats, requests, len(days), requestsEvery)
		})
	}
}
