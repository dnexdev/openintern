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

	"github.com/dnexdev/openintern/internal/classify"
	"github.com/dnexdev/openintern/internal/fetch"
	"github.com/dnexdev/openintern/internal/model"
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
	}
	var passing []int
	for i, title := range titles {
		if classify.PassesInternshipTitleGate(title) {
			passing = append(passing, i)
		}
	}
	if !reflect.DeepEqual(passing, []int{0, 3}) {
		t.Fatalf("titles passing the gate: %v, want 0 and 3", passing)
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
				if classify.PassesInternshipTitleGate(titles[i]) {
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
				if classify.PassesInternshipTitleGate(titles[i]) && !reflect.DeepEqual(all[i], jobs[i]) {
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
				board := &detailBoard{ats: ats, titles: []string{"Software Engineering Intern", "Account Executive", "Compiler Intern"},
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
			board := &detailBoard{ats: ats, titles: []string{"Account Executive", "Senior Staff Engineer", "Recruiter"}}
			jobs, err := board.fetch(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(jobs) != 3 || len(board.asked()) != 0 {
				t.Errorf("%d jobs and detail requests %v, want 3 and none", len(jobs), board.asked())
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
			"during a detail":          {"Software Engineering Intern", "Account Executive", "Compiler Intern"},
			"every title rejected":     {"Account Executive", "Senior Staff Engineer"},
			"rejected titles then one": {"Account Executive", "Senior Staff Engineer", "Compiler Intern"},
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
			if listTitle != "" && !classify.PassesInternshipTitleGate(listTitle) && classify.PassesInternshipTitleGate(detailTitle) {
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
				if !classify.PassesInternshipTitleGate(all[i].Title) && !classify.PassesInternshipTitleGate(few[i].Title) {
					continue
				}
				kept++
				if !reflect.DeepEqual(all[i], few[i]) {
					t.Errorf("posting %d differs:\n all  %+v\n skip %+v", i, all[i], few[i])
				}
			}
			t.Logf("%s: %d postings, %d pass the title gate; requests %d with every detail, %d without", fx.Name, len(all), kept, allRequests, fewRequests)
		})
	}
}
