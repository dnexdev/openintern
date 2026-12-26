package ats

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/dnexdev/openintern/internal/fetch"
	"github.com/dnexdev/openintern/internal/model"
	"github.com/dnexdev/openintern/internal/state/jsjson"
)

// wdPosting is one posting of a stub Workday board.
type wdPosting struct {
	title string
	req   string // requisition number: the end of the path, and searchable
	body  string // description words the search also matches
	copy  string // "-1" for a second posting of the same requisition
	slug  string // the title the path was made from, when it has changed since
	place string // the location in the path; Toronto when empty
	kind  string // the job type the board files it under; Regular when empty
}

func (p wdPosting) path() string {
	slug, place := p.slug, p.place
	if slug == "" {
		slug = p.title
	}
	if place == "" {
		place = "Toronto"
	}
	return "/job/" + place + "/" + strings.ReplaceAll(slug, " ", "-") + "_" + p.req + p.copy
}

// wdBoard is a stub Workday tenant that searches the way live boards were
// seen to: every word of searchText has to start a word of the title, the
// description or the requisition number; titles that match come before
// descriptions that match; a hyphen is part of a word, so "coop" does not
// find "Co-Op"; only the first page of an answer carries the total.
type wdBoard struct {
	mu       sync.Mutex
	postings []wdPosting // newest first
	// requests are "<search> <offset>" for a list request and "GET <path>"
	// for a detail, in order.
	requests []string
	// repeatsTotal puts the total on every page, as some tenants do.
	repeatsTotal bool
	// deaf makes the named searches find nothing, whatever the board holds.
	deaf func(search string) bool
	// rank, when set, orders the results of a search; it gets them in board
	// order. Live boards do not all put matching titles first.
	rank func(search string, found []wdPosting) []wdPosting
	// noList answers the named searches with status 200 and a body that has
	// no jobPostings list.
	noList func(search string) bool
	// facets, when set, is the facets of the first page of an answer, as
	// JSON. wdJobTypes makes the one live boards were seen to send.
	facets func(search string, found []wdPosting) string
	// refuse answers the n-th request (from 1) with this status when not 0.
	refuse func(n int, search string) int
}

func wdWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-'
	})
}

func wdHas(words []string, word string) bool {
	return slices.ContainsFunc(words, func(w string) bool { return strings.HasPrefix(w, word) })
}

func (b *wdBoard) search(text string) []wdPosting {
	if strings.TrimSpace(text) == "" {
		return b.postings
	}
	if b.deaf != nil && b.deaf(text) {
		return nil
	}
	var inTitle, elsewhere, inOrder []wdPosting
	for _, p := range b.postings {
		title, rest := wdWords(p.title), append(wdWords(p.body), strings.ToLower(p.req))
		all, titleOnly := true, true
		for _, word := range wdWords(text) {
			switch {
			case wdHas(title, word):
			case wdHas(rest, word):
				titleOnly = false
			default:
				all = false
			}
		}
		if all {
			inOrder = append(inOrder, p)
		}
		switch {
		case all && titleOnly:
			inTitle = append(inTitle, p)
		case all:
			elsewhere = append(elsewhere, p)
		}
	}
	if b.rank != nil {
		return b.rank(text, inOrder)
	}
	return append(inTitle, elsewhere...)
}

func (b *wdBoard) RoundTrip(req *http.Request) (*http.Response, error) {
	respond := func(status int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if req.Method != http.MethodPost {
		b.requests = append(b.requests, "GET "+req.URL.Path)
		if b.refuse != nil {
			if status := b.refuse(len(b.requests), ""); status != 0 {
				return respond(status, "")
			}
		}
		id := req.URL.Path[strings.LastIndex(req.URL.Path, "_")+1:]
		return respond(200, `{"jobPostingInfo":{"id":"id-`+id+`","jobDescription":"<p>Build software for our platform team.</p>","postedOn":"2026-12-01"}}`)
	}
	raw, _ := io.ReadAll(req.Body)
	q, err := jsjson.Parse(string(raw))
	if err != nil {
		return nil, err
	}
	text, offset := text(get(q, "searchText")), int(get(q, "offset").(float64))
	b.requests = append(b.requests, fmt.Sprintf("%s %d", text, offset))
	if b.refuse != nil {
		if status := b.refuse(len(b.requests), text); status != 0 {
			return respond(status, "")
		}
	}
	if b.noList != nil && b.noList(text) {
		return respond(200, `{"total":0,"jobPostings":null}`)
	}
	found := b.search(text)
	total := 0
	if offset == 0 || b.repeatsTotal {
		total = len(found)
	}
	var page []string
	for i := offset; i < len(found) && i < offset+20; i++ {
		p := found[i]
		page = append(page, fmt.Sprintf(`{"title":%q,"externalPath":%q,"locationsText":"Toronto","bulletFields":[%q]}`, p.title, p.path(), p.req))
	}
	facets := ""
	if b.facets != nil && offset == 0 {
		facets = `,"facets":` + b.facets(text, found)
	}
	return respond(200, fmt.Sprintf(`{"total":%d,"jobPostings":[%s]%s}`, total, strings.Join(page, ","), facets))
}

// wdJobTypes is the facets of a live first page: the job types of the whole
// result with their counts, among other facets and after a group.
func wdJobTypes(_ string, found []wdPosting) string {
	counts, order := map[string]int{}, []string{}
	for _, p := range found {
		kind := p.kind
		if kind == "" {
			kind = "Regular"
		}
		if counts[kind] == 0 {
			order = append(order, kind)
		}
		counts[kind]++
	}
	var values []string
	for _, kind := range order {
		values = append(values, fmt.Sprintf(`{"descriptor":%q,"id":"x","count":%d}`, kind, counts[kind]))
	}
	return `[{"facetParameter":"timeType","descriptor":"Full/Part-time","values":[{"descriptor":"Full time","id":"y","count":` + fmt.Sprint(len(found)) + `}]},` +
		`{"facetParameter":"workerSubType","descriptor":"Job Type","values":[` + strings.Join(values, ",") + `]},` +
		`{"facetParameter":"locationMainGroup","values":[{"facetParameter":"locations","descriptor":"Locations","values":[{"descriptor":"Toronto","id":"z","count":` + fmt.Sprint(len(found)) + `}]}]}]`
}

// lists counts the list requests, details the detail requests.
func (b *wdBoard) count() (lists, details int) {
	for _, r := range b.requests {
		if strings.HasPrefix(r, "GET ") {
			details++
		} else {
			lists++
		}
	}
	return lists, details
}

// wdOrdinary is n postings that are not internships. Every third one says
// "internal" in its description, which a search for "intern" matches.
func wdOrdinary(n int) []wdPosting {
	out := make([]wdPosting, n)
	for i := range out {
		out[i] = wdPosting{title: fmt.Sprintf("Inventory Specialist %d", i), req: fmt.Sprintf("JR%05d", i)}
		if i%3 == 0 {
			out[i].body = "Works with internal and external customers."
		}
	}
	return out
}

// wdWith puts each posting at its position on a board of ordinary postings.
func wdWith(n int, at map[int]wdPosting) *wdBoard {
	postings := wdOrdinary(n)
	for i, p := range at {
		postings[i] = p
	}
	return &wdBoard{postings: postings}
}

func wdCtx(b http.RoundTripper) (context.Context, *workdayGate) {
	g, _ := testWorkdayGate()
	return withWorkdayGate(fetch.WithRoundTripper(context.Background(), b), g), g
}

const wdToken = "acme|wd1|Careers"

func wdApplyURL(p wdPosting) string {
	board, _ := ParseWorkdayToken(wdToken)
	return WorkdayApplyURL(board, p.path())
}

func titles(jobs []model.NormalizedJob) []string {
	out := make([]string, len(jobs))
	for i, j := range jobs {
		out[i] = j.Title
	}
	slices.Sort(out)
	return out
}

// The bug this replaces: a board whose later pages say "total": 0 was read
// to its fortieth posting and no further. A whole-board read keeps the
// first total.
func TestWorkdayKeepsTheFirstTotal(t *testing.T) {
	board := &wdBoard{postings: wdOrdinary(100)}
	ctx, _ := wdCtx(board)
	jobs, err := Fetch(withWholeWorkdayBoard(ctx), "workday", wdToken)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 100 {
		t.Fatalf("%d jobs, want all 100 (it was 40 when a later page's total of 0 replaced the first)", len(jobs))
	}
}

// Internships anywhere on a big board are found, whatever their spelling,
// with a handful of requests. Reading the first forty postings found none
// of them.
func TestWorkdaySearchFindsInternshipsPastTheFortiethPosting(t *testing.T) {
	want := map[int]wdPosting{
		45:  {title: "Software Engineering Intern", req: "JR90001"},
		120: {title: "Data Science Internship", req: "JR90002"},
		200: {title: "Firmware Co-Op", req: "JR90003"},
		260: {title: "Hardware Design Test Coop", req: "JR90004"},
		333: {title: "Robotics Apprentice", req: "JR90005"},
		400: {title: "Embedded Apprenticeship", req: "JR90006"},
		470: {title: "Controls Engineering Intern/Co-op", req: "JR90007"},
	}
	board := wdWith(481, want)
	ctx, _ := wdCtx(board)
	jobs, err := Fetch(ctx, "workday", wdToken)
	if err != nil {
		t.Fatal(err)
	}
	var wantTitles []string
	for _, p := range want {
		wantTitles = append(wantTitles, p.title)
	}
	slices.Sort(wantTitles)
	if got := titles(jobs); !slices.Equal(got, wantTitles) {
		t.Fatalf("found %q, want %q", got, wantTitles)
	}
	lists, details := board.count()
	// "intern" matches 5 titles and 160 descriptions: one page with the
	// titles, one without. The other three searches fit one page each.
	if lists != 5 || details != len(want) {
		t.Fatalf("%d list and %d detail requests (%v), want 5 and %d", lists, details, board.requests, len(want))
	}
}

// A search with more than two pages of internships is read to the last of
// them, although only its first page says how many there are.
func TestWorkdaySearchReadsPastThePageTwo(t *testing.T) {
	at := map[int]wdPosting{}
	for i := range 55 {
		at[7*i] = wdPosting{title: fmt.Sprintf("Software Engineering Intern %d", i), req: fmt.Sprintf("JR8%04d", i)}
	}
	board := wdWith(600, at)
	ctx, _ := wdCtx(board)
	jobs, err := Fetch(ctx, "workday", wdToken)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 55 {
		t.Fatalf("%d jobs, want all 55 internships", len(jobs))
	}
	var internPages []string
	for _, r := range board.requests {
		if strings.HasPrefix(r, "intern ") {
			internPages = append(internPages, r)
		}
	}
	// Pages 1 to 3 hold the 55 titles; page 4 has none, which ends it.
	if want := []string{"intern 0", "intern 20", "intern 40", "intern 60"}; !slices.Equal(internPages, want) {
		t.Fatalf("pages %v, want %v", internPages, want)
	}
}

// Every kind of title the classifier's first test accepts is either found
// by one of the searches or named here as one the search cannot find.
func TestWorkdaySearchTermsCoverTheTitleGate(t *testing.T) {
	found := []string{
		"Software Engineering Intern", "INTERN - Data", "Data Science Internship", "Summer 2027 Internship Program",
		"Firmware Co-Op", "Engineering co-op (Fall)", "Hardware Coop", "Robotics Apprentice", "Machine Learning Apprenticeship",
		"Project Intern, Platform", "Campus Software Intern", "Intern/Co-op, Controls",
	}
	// "year at <company>" has no word of its own to search for.
	missed := []string{"Software Engineer, Year at Acme"}
	var at = map[int]wdPosting{}
	for i, title := range append(slices.Clone(found), missed...) {
		at[50+10*i] = wdPosting{title: title, req: fmt.Sprintf("JR7%04d", i)}
	}
	board := wdWith(300, at)
	ctx, _ := wdCtx(board)
	jobs, err := Fetch(ctx, "workday", wdToken)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(found)
	if got := titles(jobs); !slices.Equal(got, found) {
		t.Fatalf("found %q, want %q", got, found)
	}
}

// What the adapter says about stored postings is the whole of what ingest
// may retire on a searched board. These cases are one board each.
func TestWorkdayStoredPostings(t *testing.T) {
	intern := wdPosting{title: "Software Engineering Intern", req: "JR90001"}
	yearAt := wdPosting{title: "Software Engineer, Year at Acme", req: "JR90002"}
	renamed := wdPosting{title: "Software Engineer", req: "JR90003"}
	second := wdPosting{title: "Data Engineering Intern", req: "JR90004", copy: "-1"}
	closed := wdPosting{title: "Firmware Intern", req: "JR80001"}
	closedToo := wdPosting{title: "Hardware Co-Op", req: "JR80002"}
	elsewhere := "https://acme.wd1.myworkdayjobs.com/Students/job/Toronto/Research-Intern_JR70001"

	type result struct {
		titles []string
		gone   []string
		err    error
		board  *wdBoard
	}
	read := func(board *wdBoard, stored ...string) result {
		t.Helper()
		ctx, _ := wdCtx(board)
		known := model.NewKnownPostings(stored)
		jobs, err := Fetch(model.WithKnownPostings(ctx, known), "workday", wdToken)
		var gone []string
		for _, u := range stored {
			if known.Gone(u) {
				gone = append(gone, u)
			}
		}
		if !known.Searched() {
			t.Error("the read was not marked as a search")
		}
		return result{titles(jobs), gone, err, board}
	}
	requests := func(r result, prefix string) (n int) {
		for _, q := range r.board.requests {
			if strings.HasPrefix(q, prefix) {
				n++
			}
		}
		return n
	}

	t.Run("a stored posting the search returns costs nothing more", func(t *testing.T) {
		r := read(wdWith(100, map[int]wdPosting{60: intern}), wdApplyURL(intern))
		if r.err != nil || len(r.gone) != 0 || !slices.Equal(r.titles, []string{intern.title}) {
			t.Fatalf("%+v", r)
		}
		if lists, _ := r.board.count(); lists != 5 {
			t.Fatalf("requests %v, want the five of the searches", r.board.requests)
		}
	})

	t.Run("a live posting the search cannot find is asked for and kept", func(t *testing.T) {
		r := read(wdWith(100, map[int]wdPosting{60: intern, 70: yearAt}), wdApplyURL(intern), wdApplyURL(yearAt))
		if r.err != nil || len(r.gone) != 0 {
			t.Fatalf("%+v", r)
		}
		if !slices.Equal(r.titles, []string{yearAt.title, intern.title}) {
			t.Fatalf("jobs %q, want both stored postings", r.titles)
		}
		if requests(r, yearAt.req+" ") != 1 {
			t.Fatalf("requests %v, want one for the requisition", r.board.requests)
		}
	})

	t.Run("a live posting whose title is no longer an internship comes back to be judged", func(t *testing.T) {
		r := read(wdWith(100, map[int]wdPosting{70: renamed}), wdApplyURL(renamed))
		if r.err != nil || len(r.gone) != 0 || !slices.Equal(r.titles, []string{renamed.title}) {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("a second posting of a requisition is found by the number without its suffix", func(t *testing.T) {
		board := wdWith(100, map[int]wdPosting{70: second})
		board.deaf = func(search string) bool { return search == "intern" }
		r := read(board, wdApplyURL(second))
		if r.err != nil || len(r.gone) != 0 || !slices.Equal(r.titles, []string{second.title}) {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("a closed posting is gone once a live one was found the same way", func(t *testing.T) {
		r := read(wdWith(100, map[int]wdPosting{60: intern, 70: yearAt}), wdApplyURL(closed), wdApplyURL(yearAt), elsewhere)
		if r.err != nil || !slices.Equal(r.gone, []string{wdApplyURL(closed)}) {
			t.Fatalf("gone %q, %v; want only the closed posting", r.gone, r.err)
		}
		// One request each for the closed and the live posting; the live
		// one being found is the proof, so no other is made.
		if lists, _ := r.board.count(); lists != 5+2 {
			t.Fatalf("requests %v", r.board.requests)
		}
	})

	t.Run("a closed posting is gone once the requisition search found a listed posting", func(t *testing.T) {
		r := read(wdWith(100, map[int]wdPosting{60: intern}), wdApplyURL(closed), wdApplyURL(closedToo))
		if r.err != nil || len(r.gone) != 2 {
			t.Fatalf("gone %q, %v; want both closed postings", r.gone, r.err)
		}
		// Two requests for the closed postings, one to test the search on
		// a posting the "intern" search returned.
		if lists, _ := r.board.count(); lists != 5+2+1 {
			t.Fatalf("requests %v", r.board.requests)
		}
	})

	t.Run("no search returned anything: the test posting comes from the board itself", func(t *testing.T) {
		postings := make([]wdPosting, 30)
		for i := range postings {
			postings[i] = wdPosting{title: fmt.Sprintf("Loader Operator %d", i), req: fmt.Sprintf("JR%05d", i)}
		}
		r := read(&wdBoard{postings: postings}, wdApplyURL(closed))
		if r.err != nil || !slices.Equal(r.gone, []string{wdApplyURL(closed)}) || len(r.titles) != 0 {
			t.Fatalf("%+v", r)
		}
		want := []string{"intern 0", "co-op 0", "coop 0", "apprentice 0", closed.req + " 0", " 0", "JR00000 0"}
		if !slices.Equal(r.board.requests, want) {
			t.Fatalf("requests %v, want %v", r.board.requests, want)
		}
	})

	t.Run("a board that lists nothing at all has closed everything", func(t *testing.T) {
		r := read(&wdBoard{}, wdApplyURL(closed))
		if r.err != nil || !slices.Equal(r.gone, []string{wdApplyURL(closed)}) {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("a requisition search that finds nothing proves nothing", func(t *testing.T) {
		board := wdWith(100, map[int]wdPosting{60: intern})
		board.deaf = func(search string) bool { return strings.HasPrefix(search, "JR") }
		r := read(board, wdApplyURL(closed), wdApplyURL(intern))
		if r.err != nil || len(r.gone) != 0 {
			t.Fatalf("gone %q, %v; want nothing called gone", r.gone, r.err)
		}
	})

	t.Run("every search suddenly returns nothing: nothing is gone", func(t *testing.T) {
		board := wdWith(100, map[int]wdPosting{60: intern, 70: closedToo})
		board.deaf = func(string) bool { return true }
		r := read(board, wdApplyURL(intern), wdApplyURL(closedToo))
		if r.err != nil || len(r.gone) != 0 || len(r.titles) != 0 {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("a requisition search cut off at a full page decides nothing", func(t *testing.T) {
		// Thirty postings mention the closed requisition's number.
		postings := wdOrdinary(60)
		for i := range 30 {
			postings[i].body = "See also " + closed.req
		}
		postings[45] = intern
		r := read(&wdBoard{postings: postings}, wdApplyURL(closed), wdApplyURL(intern))
		if r.err != nil || len(r.gone) != 0 {
			t.Fatalf("gone %q, %v; want nothing called gone", r.gone, r.err)
		}
	})

	// An answer that is not a list of postings says nothing: not that the
	// posting is gone, and not that the board is empty.
	t.Run("an answer without a list to a requisition request decides nothing", func(t *testing.T) {
		board := wdWith(100, map[int]wdPosting{60: intern})
		board.noList = func(search string) bool { return search == closed.req }
		r := read(board, wdApplyURL(closed), wdApplyURL(intern))
		if r.err != nil || len(r.gone) != 0 {
			t.Fatalf("gone %q, %v; want nothing called gone", r.gone, r.err)
		}
	})

	t.Run("an answer without a list from the board itself is not an empty board", func(t *testing.T) {
		postings := make([]wdPosting, 30)
		for i := range postings {
			postings[i] = wdPosting{title: fmt.Sprintf("Loader Operator %d", i), req: fmt.Sprintf("JR%05d", i)}
		}
		board := &wdBoard{postings: postings}
		board.noList = func(search string) bool { return search == "" }
		r := read(board, wdApplyURL(closed))
		if r.err != nil || len(r.gone) != 0 {
			t.Fatalf("gone %q, %v; want nothing called gone", r.gone, r.err)
		}
	})

	t.Run("a closed second posting is gone although the first of its requisition is listed", func(t *testing.T) {
		first := wdPosting{title: second.title, req: second.req}
		r := read(wdWith(100, map[int]wdPosting{70: first}), wdApplyURL(second), wdApplyURL(first))
		if r.err != nil || !slices.Equal(r.gone, []string{wdApplyURL(second)}) {
			t.Fatalf("gone %q, %v; want only the second posting", r.gone, r.err)
		}
	})

	t.Run("a stored link without a requisition number is left alone", func(t *testing.T) {
		board, _ := ParseWorkdayToken(wdToken)
		r := read(wdWith(100, map[int]wdPosting{60: intern}), WorkdayApplyURL(board, "/job/Toronto/Firmware-Intern"), WorkdayJobsURL(board))
		if r.err != nil || len(r.gone) != 0 {
			t.Fatalf("%+v", r)
		}
		if lists, _ := r.board.count(); lists != 5 {
			t.Fatalf("requests %v, want the five of the searches", r.board.requests)
		}
	})

	for _, status := range []int{429, 403, 500} {
		t.Run(fmt.Sprintf("HTTP %d while asking for a stored posting fails the read", status), func(t *testing.T) {
			board := wdWith(100, map[int]wdPosting{60: intern})
			board.refuse = func(_ int, search string) int {
				if search == closed.req {
					return status
				}
				return 0
			}
			r := read(board, wdApplyURL(closed), wdApplyURL(closedToo))
			var f *fetch.Failure
			if !errors.As(r.err, &f) || f.Status != status || len(r.gone) != 0 {
				t.Fatalf("gone %q, err %v; want a failed read and nothing called gone", r.gone, r.err)
			}
		})
	}
}

// Without stored postings to ask about (tools, or a company with no active
// job) the read is the searches and nothing else.
func TestWorkdaySearchWithoutStoredPostings(t *testing.T) {
	board := wdWith(100, nil)
	ctx, _ := wdCtx(board)
	for _, ctx := range []context.Context{ctx, model.WithKnownPostings(ctx, model.NewKnownPostings(nil))} {
		board.requests = nil
		jobs, err := Fetch(ctx, "workday", wdToken)
		if err != nil || len(jobs) != 0 {
			t.Fatalf("%d jobs, %v", len(jobs), err)
		}
		if want := []string{"intern 0", "co-op 0", "coop 0", "apprentice 0"}; !slices.Equal(board.requests, want) {
			t.Fatalf("requests %v, want %v", board.requests, want)
		}
	}
}

func TestWorkdayRequisitions(t *testing.T) {
	for path, want := range map[string][]string{
		"/job/Dallas-TX/Software-Engineering-Intern_JR113335":   {"JR113335"},
		"/job/Dallas-TX/QA-Engineering-Intern_JR111181-1":       {"JR111181", "JR111181-1"},
		"/job/USA---Remote/Agentic-AI-Engineer-Co-Op_Req-66015": {"Req-66015"},
		"/job/Remote/Product-Manager-Co-op_R003505":             {"R003505"},
		"/job/Remote/Analyst_R-12":                              {"R-12"},
		"/job/Remote/Analyst":                                   nil,
		"/job/Remote/Data_Analyst":                              nil,
		"/job/Remote/Analyst_":                                  nil,
		"":                                                      nil,
	} {
		if got := workdayRequisitions(path); !slices.Equal(got, want) {
			t.Errorf("workdayRequisitions(%q) = %q, want %q", path, got, want)
		}
	}
}

// A searched board goes through the same gate as a board read whole: one
// request at a time with the pause before each, one request to a tenant
// that refuses its first, and a failed read when a tenant keeps refusing.
func TestWorkdaySearchGoesThroughTheGate(t *testing.T) {
	intern := wdPosting{title: "Software Engineering Intern", req: "JR90001"}
	closed := wdPosting{title: "Firmware Intern", req: "JR80001"}

	t.Run("paced", func(t *testing.T) {
		g, clock := testWorkdayGate()
		board := wdWith(100, map[int]wdPosting{60: intern})
		ctx := model.WithKnownPostings(withWorkdayGate(fetch.WithRoundTripper(context.Background(), board), g), model.NewKnownPostings([]string{wdApplyURL(closed)}))
		if _, err := Fetch(ctx, "workday", wdToken); err != nil {
			t.Fatal(err)
		}
		if len(clock.sleeps) != len(board.requests)-1 {
			t.Fatalf("%d pauses for %d requests, want one before every request but the first", len(clock.sleeps), len(board.requests))
		}
		for _, d := range clock.sleeps {
			if d != workdayInterval {
				t.Fatalf("pauses %v, want %s each", clock.sleeps, workdayInterval)
			}
		}
	})

	t.Run("refused at the first request", func(t *testing.T) {
		g, clock := testWorkdayGate()
		board := wdWith(100, map[int]wdPosting{60: intern})
		board.refuse = func(int, string) int { return 429 }
		known := model.NewKnownPostings([]string{wdApplyURL(intern)})
		ctx := model.WithKnownPostings(withWorkdayGate(fetch.WithRoundTripper(context.Background(), board), g), known)
		_, err := Fetch(ctx, "workday", wdToken)
		wantThrottled(t, err, 429, "HTTP 429")
		if len(board.requests) != 1 || len(clock.sleeps) != 0 {
			t.Fatalf("requests %v, sleeps %v; want one request and no wait", board.requests, clock.sleeps)
		}
		if known.Gone(wdApplyURL(intern)) {
			t.Fatal("a refused read called a posting gone")
		}
	})

	t.Run("refused part-way", func(t *testing.T) {
		g, clock := testWorkdayGate()
		board := wdWith(100, map[int]wdPosting{60: intern})
		board.refuse = func(n int, _ string) int {
			if n > 2 {
				return 429
			}
			return 0
		}
		known := model.NewKnownPostings([]string{wdApplyURL(closed)})
		ctx := model.WithKnownPostings(withWorkdayGate(fetch.WithRoundTripper(context.Background(), board), g), known)
		_, err := Fetch(ctx, "workday", wdToken)
		wantThrottled(t, err, 429, "HTTP 429")
		if len(board.requests) != 2+len(workdayCoolDowns)+1 {
			t.Fatalf("requests %v, want the refused one once per cool-down and once more", board.requests)
		}
		var waited, want time.Duration
		for _, d := range clock.sleeps[2:] {
			waited += d
		}
		for _, d := range workdayCoolDowns {
			want += d
		}
		if waited != want {
			t.Fatalf("waited %s on the refused request, want %s", waited, want)
		}
		if known.Gone(wdApplyURL(closed)) {
			t.Fatal("a throttled read called a posting gone")
		}
	})
}

// wdShapes are the kinds of board the ingest history shows: most say their
// total on the first page only, a few are small, a few are very large and
// repeat the total on every page.
func wdShapes() map[string]*wdBoard {
	intern := func(i int) wdPosting {
		return wdPosting{title: fmt.Sprintf("Software Engineering Intern %d", i), req: fmt.Sprintf("JR9%04d", i)}
	}
	big := map[int]wdPosting{}
	for i := range 30 {
		big[40*i+7] = intern(i)
	}
	for i := range 5 {
		big[200*i+111] = wdPosting{title: fmt.Sprintf("Firmware Co-Op %d", i), req: fmt.Sprintf("JR8%04d", i)}
	}
	shapes := map[string]*wdBoard{
		"no internships, 400 postings":    wdWith(400, nil),
		"3 internships in 400 postings":   wdWith(400, map[int]wdPosting{10: intern(1), 45: intern(2), 200: intern(3)}),
		"2 internships in 25 postings":    wdWith(25, map[int]wdPosting{3: intern(1), 12: intern(2)}),
		"35 internships in 1500 postings": wdWith(1500, big),
	}
	// The two live answers to "co-op". A small board whose every posting
	// mentions co-op, in board order, two co-op titles among them.
	small := wdMentioning(23)
	small[6] = wdPosting{title: "Data Science Co-op", req: "JR70001", body: "A co-op term.", kind: "Coop (Fixed Term)"}
	small[12] = wdPosting{title: "Software Engineer Co-op", req: "JR70002", body: "A co-op term.", kind: "Coop (Fixed Term)"}
	inBoardOrder := func(_ string, found []wdPosting) []wdPosting { return found }
	shapes["2 co-ops in 23 postings that all say co-op"] = &wdBoard{postings: small, rank: inBoardOrder, facets: wdJobTypes}
	shapes["the same without job types"] = &wdBoard{postings: slices.Clone(small), rank: inBoardOrder}
	// And a board where 162 of 400 postings mention co-op, three of them
	// intern titles, none a co-op title.
	large := wdOrdinary(400)
	for i := range 162 {
		large[2*i].body = "Intern and co-op program."
	}
	for i := range 3 {
		large[100+2*i].title = fmt.Sprintf("Software Engineering Intern %d", i)
		large[100+2*i].kind = "Intern (Fixed Term)"
	}
	shapes["3 internships, 162 of 400 postings say co-op"] = &wdBoard{postings: large, rank: wdInternsFirst, facets: wdJobTypes}
	shapes["the same without job types, 162"] = &wdBoard{postings: slices.Clone(large), rank: wdInternsFirst}
	shapes["35 internships in 1500 postings"].repeatsTotal = true
	shapes["2 internships in 25 postings"].repeatsTotal = true
	return shapes
}

// Requests per board. Before the search (measured with this stub on the
// adapter as it was): 2 list requests and 0 of 0 internships; 2 and 1 of 3;
// 2 and 2 of 2; 75 and 35 of 35. The read of the first two boards stopped at
// the fortieth posting.
func TestWorkdayRequestsPerBoard(t *testing.T) {
	for name, want := range map[string]struct{ lists, found int }{
		"no internships, 400 postings":    {4, 0},
		"3 internships in 400 postings":   {5, 3},
		"2 internships in 25 postings":    {4, 2},
		"35 internships in 1500 postings": {6, 35},
		// The job types of the first page end each search there.
		"2 co-ops in 23 postings that all say co-op":   {4, 2},
		"3 internships, 162 of 400 postings say co-op": {4, 3},
		// Without them: one page of "intern" and two of "co-op"; two pages
		// of "intern" and three of "co-op".
		"the same without job types":      {5, 2},
		"the same without job types, 162": {7, 3},
	} {
		board := wdShapes()[name]
		ctx, _ := wdCtx(board)
		jobs, err := Fetch(ctx, "workday", wdToken)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		lists, details := board.count()
		t.Logf("%s: %d list requests, %d detail requests, %d internships", name, lists, details, len(jobs))
		if lists != want.lists || len(jobs) != want.found || details != want.found {
			t.Errorf("%s: %d list and %d detail requests for %d internships, want %d list requests and %d internships",
				name, lists, details, len(jobs), want.lists, want.found)
		}
	}
}

// wdMentioning is n ordinary postings whose descriptions all mention co-op
// and intern programs, as boilerplate does on live boards.
func wdMentioning(n int) []wdPosting {
	out := wdOrdinary(n)
	for i := range out {
		out[i].body = "We run co-op and internal mobility programs."
	}
	return out
}

// wdInternsFirst orders results as the live board with three interns did
// for both "intern" and "co-op": the intern titles, then the rest.
func wdInternsFirst(_ string, found []wdPosting) []wdPosting {
	var first, rest []wdPosting
	for _, p := range found {
		if strings.Contains(p.title, "Intern ") {
			first = append(first, p)
		} else {
			rest = append(rest, p)
		}
	}
	return append(first, rest...)
}

func pagesOf(b *wdBoard, search string) (n int) {
	for _, r := range b.requests {
		if strings.HasPrefix(r, search+" ") {
			n++
		}
	}
	return n
}

// Live answers to "co-op" (December 2026) do not put co-op titles first.
// One board returned its 23 postings in what looks like date order, the two
// co-op titles 7th and 13th. So a page of "co-op" results without a co-op
// title says nothing about the pages after it. On a board that sends no
// facets the search is read on, three pages at most.
func TestWorkdayCoopSearchReadsPastPagesWithoutATitle(t *testing.T) {
	coop := func(i int) wdPosting {
		return wdPosting{title: fmt.Sprintf("Software Engineering Co-Op %d", i), req: fmt.Sprintf("JR9%04d", i), body: "A co-op term."}
	}
	inBoardOrder := func(_ string, found []wdPosting) []wdPosting { return found }

	t.Run("co-op titles anywhere in the results", func(t *testing.T) {
		postings := wdMentioning(70)
		postings[6], postings[12], postings[55] = coop(1), coop(2), coop(3)
		board := &wdBoard{postings: postings, rank: inBoardOrder}
		ctx, _ := wdCtx(board)
		jobs, err := Fetch(ctx, "workday", wdToken)
		if err != nil || len(jobs) != 3 {
			t.Fatalf("%q, %v; want the three co-ops, the third behind a full page without one", titles(jobs), err)
		}
	})

	t.Run("the first co-op title behind a full page without one", func(t *testing.T) {
		postings := wdMentioning(70)
		postings[25] = coop(1)
		board := &wdBoard{postings: postings, rank: inBoardOrder}
		ctx, _ := wdCtx(board)
		jobs, err := Fetch(ctx, "workday", wdToken)
		if err != nil || len(jobs) != 1 {
			t.Fatalf("%q, %v; want the co-op on the second page", titles(jobs), err)
		}
	})

	// The other live answer: 162 results, the board's three intern titles
	// first (their descriptions say co-op), then ordinary jobs. An intern
	// title there is no sign of where a co-op title would be.
	t.Run("intern titles first, a co-op title behind them", func(t *testing.T) {
		postings := wdMentioning(162)
		for i := range 3 {
			postings[100+i] = wdPosting{title: fmt.Sprintf("Software Engineering Intern %d", i), req: fmt.Sprintf("JR8%04d", i), body: "Intern and co-op program."}
		}
		postings[45] = coop(1)
		board := &wdBoard{postings: postings, rank: wdInternsFirst}
		ctx, _ := wdCtx(board)
		jobs, err := Fetch(ctx, "workday", wdToken)
		if err != nil || len(jobs) != 4 {
			t.Fatalf("%q, %v; want the three interns and the co-op", titles(jobs), err)
		}
		if co, in := pagesOf(board, "co-op"), pagesOf(board, "intern"); co != workdayMaxUnrankedPages || in != 2 {
			t.Fatalf("%d pages of co-op and %d of intern, want %d and 2: %v", co, in, workdayMaxUnrankedPages, board.requests)
		}
	})

	t.Run("no more than the cap, and the log says so", func(t *testing.T) {
		postings := wdMentioning(400)
		postings[30], postings[150] = coop(1), coop(2)
		board := &wdBoard{postings: postings, rank: inBoardOrder}
		ctx, g := wdCtx(board)
		var logged []string
		g.logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
		jobs, err := Fetch(ctx, "workday", wdToken)
		if err != nil || len(jobs) != 1 {
			t.Fatalf("%q, %v; want the co-op within the first 60 results only", titles(jobs), err)
		}
		if n := pagesOf(board, "co-op"); n != 3 {
			t.Fatalf("%d pages of co-op, want 3", n)
		}
		if len(logged) != 1 || !strings.Contains(logged[0], `"co-op" stopped after 60 of 400`) {
			t.Fatalf("log %q, want one line naming the search, what was read and its total", logged)
		}
	})
}

// The first page of a live answer counts the whole result by job type. A
// search that has returned as many internship titles as the board counts
// internships among its results has them all, and ends.
func TestWorkdayJobTypeCountEndsASearch(t *testing.T) {
	inBoardOrder := func(_ string, found []wdPosting) []wdPosting { return found }
	coop := func(i int, kind string) wdPosting {
		return wdPosting{title: fmt.Sprintf("Software Engineering Co-Op %d", i), req: fmt.Sprintf("JR9%04d", i), body: "A co-op term.", kind: kind}
	}
	fetch := func(t *testing.T, board *wdBoard, want int) {
		t.Helper()
		ctx, _ := wdCtx(board)
		jobs, err := Fetch(ctx, "workday", wdToken)
		if err != nil || len(jobs) != want {
			t.Fatalf("%q, %v; want %d", titles(jobs), err, want)
		}
	}

	// 23 results, "Coop (Fixed Term)": 2, the two co-op titles 7th and 13th.
	t.Run("a small board whose postings all say co-op", func(t *testing.T) {
		postings := wdMentioning(23)
		postings[6], postings[12] = coop(1, "Coop (Fixed Term)"), coop(2, "Coop (Fixed Term)")
		board := &wdBoard{postings: postings, rank: inBoardOrder, facets: wdJobTypes}
		fetch(t, board, 2)
		if n := pagesOf(board, "co-op"); n != 1 {
			t.Fatalf("%d pages of co-op, want 1: %v", n, board.requests)
		}
	})

	// 78 results of "intern" and 162 of "co-op", "Intern (Fixed Term)": 3
	// in both, the three intern titles first.
	t.Run("a large board with three interns", func(t *testing.T) {
		postings := wdMentioning(162)
		for i := range 3 {
			postings[100+i] = wdPosting{title: fmt.Sprintf("Software Engineering Intern %d", i), req: fmt.Sprintf("JR8%04d", i),
				body: "Intern and co-op program.", kind: "Intern (Fixed Term)"}
		}
		board := &wdBoard{postings: postings, rank: wdInternsFirst, facets: wdJobTypes}
		fetch(t, board, 3)
		if co, in := pagesOf(board, "co-op"), pagesOf(board, "intern"); co != 1 || in != 1 {
			t.Fatalf("%d pages of co-op and %d of intern, want 1 and 1: %v", co, in, board.requests)
		}
	})

	// The board files no posting under an internship kind: its count is 0
	// and says nothing.
	t.Run("a count of 0 does not end the search", func(t *testing.T) {
		postings := wdMentioning(70)
		postings[25] = coop(1, "")
		board := &wdBoard{postings: postings, rank: inBoardOrder, facets: wdJobTypes}
		fetch(t, board, 1)
		if n := pagesOf(board, "co-op"); n != 3 {
			t.Fatalf("%d pages of co-op, want 3: %v", n, board.requests)
		}
	})

	// The board counts three co-ops and two have a co-op title (the third
	// is a "Student Program"): the count is never reached.
	t.Run("a count larger than the titles found", func(t *testing.T) {
		postings := wdMentioning(70)
		postings[6], postings[25] = coop(1, "Coop (Fixed Term)"), coop(2, "Coop (Fixed Term)")
		postings[30] = wdPosting{title: "Student Program", req: "JR70003", body: "A co-op term.", kind: "Coop (Fixed Term)"}
		board := &wdBoard{postings: postings, rank: inBoardOrder, facets: wdJobTypes}
		fetch(t, board, 2)
		if n := pagesOf(board, "co-op"); n != 3 {
			t.Fatalf("%d pages of co-op, want 3: %v", n, board.requests)
		}
	})

	// The count is reached on the second page, not the first.
	t.Run("the count is reached on a later page", func(t *testing.T) {
		postings := wdMentioning(70)
		postings[6], postings[25] = coop(1, "Coop (Fixed Term)"), coop(2, "Coop (Fixed Term)")
		board := &wdBoard{postings: postings, rank: inBoardOrder, facets: wdJobTypes}
		fetch(t, board, 2)
		if n := pagesOf(board, "co-op"); n != 2 {
			t.Fatalf("%d pages of co-op, want 2: %v", n, board.requests)
		}
	})

	// Facets out of the shape seen are not believed: each of these would
	// end the search after its first page if read loosely, and the second
	// co-op is on the second page.
	for name, facets := range map[string]string{
		"not a list":            `{"facetParameter":"workerSubType","values":[{"descriptor":"Coop","count":1}]}`,
		"null":                  `null`,
		"values not a list":     `[{"facetParameter":"workerSubType","values":{"descriptor":"Coop","count":1}}]`,
		"count as text":         `[{"facetParameter":"workerSubType","values":[{"descriptor":"Coop","count":"1"}]}]`,
		"count missing":         `[{"facetParameter":"workerSubType","values":[{"descriptor":"Coop"},{"descriptor":"Intern","count":1}]}]`,
		"negative count":        `[{"facetParameter":"workerSubType","values":[{"descriptor":"Coop","count":-1},{"descriptor":"Intern","count":2}]}]`,
		"fractional count":      `[{"facetParameter":"workerSubType","values":[{"descriptor":"Coop","count":0.5}]}]`,
		"name not text":         `[{"facetParameter":"workerSubType","values":[{"descriptor":7,"count":1},{"descriptor":"Coop","count":1}]}]`,
		"a value not an object": `[{"facetParameter":"workerSubType","values":["Coop",{"descriptor":"Coop","count":1}]}]`,
		"another facet":         `[{"facetParameter":"jobFamilyGroup","values":[{"descriptor":"Coop","count":1}]}]`,
		"nested too deep":       `[{"values":[{"values":[{"values":[{"values":[{"facetParameter":"workerSubType","values":[{"descriptor":"Coop","count":1}]}]}]}]}]}]`,
	} {
		t.Run("malformed: "+name, func(t *testing.T) {
			postings := wdMentioning(70)
			postings[6], postings[25] = coop(1, ""), coop(2, "")
			board := &wdBoard{postings: postings, rank: inBoardOrder, facets: func(string, []wdPosting) string { return facets }}
			fetch(t, board, 2)
		})
	}
}

func TestWorkdayInternshipCount(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
		n            int
		ok           bool
	}{
		{"a co-op board", `{"facets":[{"facetParameter":"workerSubType","descriptor":"Job Type","values":[
			{"descriptor":"Contractor","id":"a","count":9},{"descriptor":"Coop (Fixed Term)","id":"b","count":2},
			{"descriptor":"Regular","id":"c","count":11},{"descriptor":"Temporary","id":"d","count":1}]}]}`, 2, true},
		{"an intern board", `{"facets":[{"facetParameter":"Location_Country","values":[{"descriptor":"Canada","count":22}]},
			{"facetParameter":"workerSubType","descriptor":"Job Type","values":[{"descriptor":"Regular","count":74},
			{"descriptor":"Intern (Fixed Term)","count":3},{"descriptor":"Contractor","count":1}]}]}`, 3, true},
		{"several kinds", `{"facets":[{"facetParameter":"workerSubType","values":[{"descriptor":"Intern","count":3},
			{"descriptor":"Co-op","count":2},{"descriptor":"Apprentice","count":1},{"descriptor":"Internal Only","count":40}]}]}`, 6, true},
		{"inside a group", `{"facets":[{"facetParameter":"group","values":[{"facetParameter":"workerSubType","values":[{"descriptor":"Intern","count":4}]}]}]}`, 4, true},
		{"no internship kind", `{"facets":[{"facetParameter":"workerSubType","values":[{"descriptor":"Regular","count":74}]}]}`, 0, true},
		{"no values", `{"facets":[{"facetParameter":"workerSubType","values":[]}]}`, 0, true},
		{"no facets", `{"total":0,"jobPostings":[]}`, 0, false},
		{"empty facets", `{"facets":[]}`, 0, false},
		{"a huge count", `{"facets":[{"facetParameter":"workerSubType","values":[{"descriptor":"Intern","count":1e30}]}]}`, 0, false},
	} {
		answer, err := jsjson.Parse(tc.answer)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if n, ok := workdayInternshipCount(answer); n != tc.n || ok != tc.ok {
			t.Errorf("%s: %d, %v; want %d, %v", tc.name, n, ok, tc.n, tc.ok)
		}
	}
}

// A page of "intern" results is judged by intern titles only: a co-op title
// among description matches does not keep the search going.
func TestWorkdayInternSearchStopsOnItsOwnTitles(t *testing.T) {
	postings := wdOrdinary(120) // every third says "internal"
	postings[0] = wdPosting{title: "Software Engineering Intern", req: "JR90001"}
	postings[90] = wdPosting{title: "Firmware Co-Op", req: "JR90002", body: "internal tools"}
	board := &wdBoard{postings: postings}
	ctx, _ := wdCtx(board)
	jobs, err := Fetch(ctx, "workday", wdToken)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("%q, %v", titles(jobs), err)
	}
	if n := pagesOf(board, "intern"); n != 2 {
		t.Fatalf("%d pages of intern, want 2: %v", n, board.requests)
	}
}
