package ats

import (
	"context"
	"regexp"
	"strings"

	"github.com/dnexdev/openintern/internal/classify"
	"github.com/dnexdev/openintern/internal/fetch"
	"github.com/dnexdev/openintern/internal/model"
	"github.com/dnexdev/openintern/internal/state/jsjson"
)

// A Workday board is read through its own search, not from its first
// posting to its last: a board holds hundreds or thousands of postings and
// a few of them are internships.
//
// What the search was seen to do (live boards, December 2026):
//   - Every word of searchText has to match, so the kinds of title are asked
//     for one at a time.
//   - A word also matches inside job descriptions, so most results of a
//     search are ordinary jobs.
//   - "intern" put the titles with the word first, on both boards asked:
//     20 of the first 20 on one; on the other its 3 intern titles, then
//     ordinary jobs to the end of the second page. It finds "Internship".
//   - "co-op" does not. One board returned nearly all its postings, 23, in
//     what looks like date order, its two co-op titles 7th and 13th. The
//     other returned 162 with no co-op title on the first page.
//   - "coop" does not find "Co-Op", so both spellings are asked for.
//   - "apprentice" returned nothing on the one board asked, so nothing is
//     known of how its results are ordered.
//   - A requisition number finds its posting (two boards).
//   - Only the first page of an answer is sure to carry the total; the
//     second page of one board said 0 and still held 20 postings.
//
//   - The first page of an answer carries facets: counts over the whole
//     result. One of them, workerSubType, had "Coop (Fixed Term)": 2 on the
//     first board, whose 23 results held exactly two co-op titles, and
//     "Intern (Fixed Term)": 3 on the other for both "intern" (78 results)
//     and "co-op" (162), which held exactly its three intern titles. Two
//     boards; other tenants may name their job types otherwise or not at
//     all.
//
// So a search ends as soon as it has returned as many internship titles as
// that facet counts internships in its results. Where the facet does not
// say, "intern" is read until a full page has no intern title, and the
// other searches for workdayMaxUnrankedPages pages. A co-op or apprentice
// title behind those pages, on a board without the facet, is not found.
// The facet only ever ends a search: it never says a posting is gone or a
// board empty.
//
// So the results are not the board, and a posting missing from them is not
// known to be closed. Every stored posting the searches did not return is
// asked for by its requisition number, and only one the board does not
// return then either is reported gone (model.KnownPostings). The number is
// what names a posting: the rest of its link changes when the employer
// edits the title or the location.

// workdaySearchTerms are the searches made on every board. Between them
// they cover each kind of title classify.HasInternshipWord accepts, except
// "year at <company>" with no other such word, which has no word to search
// for.
var workdaySearchTerms = []string{"intern", "co-op", "coop", "apprentice"}

const (
	workdayPageSize = 20
	// workdayMaxSearchPages is the most pages one search is read to.
	workdayMaxSearchPages = 25
	// workdayMaxUnrankedPages is the most pages read of a search whose
	// results are in no known order, so that no page says what the next
	// holds. It is small on purpose: boards were seen to refuse after about
	// 13 requests, a refused read refreshes none of the board's listings,
	// and few listings have a co-op title. Titles past it are not found;
	// the log says when a search was cut.
	workdayMaxUnrankedPages = 3
)

// workdayRankedSearch is the one search seen to put its titles first, and
// what such a title contains.
const workdayRankedSearch = "intern"

type wholeWorkdayBoardKey struct{}

// withWholeWorkdayBoard makes the Workday adapter read a board from its
// first posting to its last, as the TypeScript adapter did (fixture parity
// tests, and the gate tests, which count pages).
func withWholeWorkdayBoard(ctx context.Context) context.Context {
	return context.WithValue(ctx, wholeWorkdayBoardKey{}, true)
}

func wholeWorkdayBoard(ctx context.Context) bool {
	on, _ := ctx.Value(wholeWorkdayBoardKey{}).(bool)
	return on
}

// workdayPages reads the results of one search ("" lists the board) page by
// page, and returns them with the total the board gave. more, when set, is
// asked after every full page, with the answer it came in, whether to read
// on.
func workdayPages(ctx context.Context, board WorkdayBoard, search string, more func(answer any, page []any) bool) ([]any, int, error) {
	listURL := WorkdayJobsURL(board)
	var postings []any
	total := -1
	for offset := 0; total < 0 || offset < total; offset += workdayPageSize {
		page, err := workdayJSON(ctx, listURL, fetch.Options{Method: "POST",
			Body: string(jsjson.Marshal(jsObject("appliedFacets", jsObject(), "limit", workdayPageSize, "offset", offset, "searchText", search)))})
		if err != nil {
			return nil, 0, err
		}
		batch := array(get(page, "jobPostings"))
		// The first total that is not 0 is kept: later pages of many boards
		// say 0, which used to end the read at the second page.
		if n, ok := get(page, "total").(float64); ok && total <= 0 {
			total = jsTotal(n)
		}
		postings = append(postings, batch...)
		if len(batch) < workdayPageSize {
			break
		}
		if more != nil && !more(page, batch) {
			break
		}
	}
	return postings, max(total, 0), nil
}

// workdayInternshipCount is how many of a search's results the board itself
// files under an internship kind of job: the sum of the workerSubType facet
// counts whose name is an internship word ("Intern (Fixed Term)", "Coop
// (Fixed Term)"). ok is false when the answer has no such facet or the
// facet is not in the shape seen, and then the count means nothing.
func workdayInternshipCount(answer any) (n int, ok bool) {
	facet := workdayFacet(get(answer, "facets"), "workerSubType", 0)
	if facet == nil {
		return 0, false
	}
	values, isList := get(facet, "values").([]any)
	if !isList {
		return 0, false
	}
	for _, v := range values {
		name, named := get(v, "descriptor").(string)
		count, counted := get(v, "count").(float64)
		// One value out of shape and the whole facet is not trusted: the
		// malformed one could be the internships.
		if !named || !counted || count < 0 || count > 1e6 || count != float64(int(count)) {
			return 0, false
		}
		if classify.HasInternshipWord(name) {
			n += int(count)
		}
	}
	return n, true
}

// workdayFacet finds the facet with this parameter. Facets nest: a group
// holds its facets as its values.
func workdayFacet(facets any, parameter string, depth int) any {
	list, _ := facets.([]any)
	for _, f := range list {
		if name, _ := get(f, "facetParameter").(string); name == parameter {
			return f
		}
	}
	if depth < 2 {
		for _, f := range list {
			if found := workdayFacet(get(f, "values"), parameter, depth+1); found != nil {
				return found
			}
		}
	}
	return nil
}

func workdayTitle(posting any) string { return textOr(get(posting, "title"), "Untitled") }

// workdayPath is a posting's externalPath, or "" when it has none.
func workdayPath(posting any) string {
	path, _ := get(posting, "externalPath").(string)
	return path
}

// workdayInternships is the board's postings with an internship title, and
// every stored posting the board still lists.
func workdayInternships(ctx context.Context, board WorkdayBoard) ([]any, error) {
	gate := workdayGateFrom(ctx)
	host := workdayTenant(WorkdayJobsURL(board))
	var out []any
	listed := map[string]any{} // every posting a search returned, by path
	kept := map[string]bool{}  // the ones in out
	keep := func(p any) {
		key := workdayPath(p)
		if key == "" {
			key = "title " + workdayTitle(p)
		}
		if !kept[key] {
			kept[key] = true
			out = append(out, p)
		}
	}
	for _, term := range workdaySearchTerms {
		pages, capped := 0, false
		titled, counted := 0, -1
		results, total, err := workdayPages(ctx, board, term, func(answer any, page []any) bool {
			pages++
			// Only the first page of an answer carries the facets.
			if pages == 1 {
				if n, ok := workdayInternshipCount(answer); ok {
					counted = n
				}
			}
			for _, p := range page {
				if classify.HasInternshipWord(workdayTitle(p)) {
					titled++
				}
			}
			// The board counts this many internships among the results and
			// that many titles are in: the rest are ordinary jobs. A count
			// of 0 is no reason to stop: the board may not file its
			// internships under a job type at all.
			if counted > 0 && titled >= counted {
				return false
			}
			if term != workdayRankedSearch {
				capped = pages >= workdayMaxUnrankedPages
				return !capped
			}
			if capped = pages >= workdayMaxSearchPages; capped {
				return false
			}
			// Intern titles come first, so a page without one means the
			// rest matched in their descriptions only. Another kind of
			// title on the page says nothing: it is there by its
			// description too.
			for _, p := range page {
				title := workdayTitle(p)
				if classify.HasInternshipWord(title) && strings.Contains(strings.ToLower(title), workdayRankedSearch) {
					return true
				}
			}
			return false
		})
		if err != nil {
			return nil, err
		}
		if capped && total > len(results) {
			gate.logf("%s: search %q stopped after %d of %d results", host, term, len(results), total)
		}
		for _, p := range results {
			if path := workdayPath(p); path != "" && listed[path] == nil {
				listed[path] = p
			}
			if classify.HasInternshipWord(workdayTitle(p)) {
				keep(p)
			}
		}
	}

	known := model.KnownPostingsFrom(ctx)
	if known == nil {
		return out, nil
	}
	known.MarkSearched()
	prefix := workdayOrigin(board) + "/" + board.Site
	var missing []string
	proven := false // a requisition search found its posting on this board
	asked := map[string]bool{}
	for _, applyURL := range known.ApplyURLs() {
		path, ok := strings.CutPrefix(applyURL, prefix)
		if !ok || !strings.HasPrefix(path, "/") || asked[path] {
			continue // another board's posting, or one already asked for
		}
		asked[path] = true
		if p := listed[path]; p != nil {
			keep(p)
			continue
		}
		p, found, err := workdayLookUp(ctx, board, path)
		if err != nil {
			return nil, err
		}
		switch found {
		case workdayListed:
			proven = true
			keep(p)
			if now := workdayPath(p); now != path {
				known.MarkListedAt(applyURL, WorkdayApplyURL(board, now))
			}
		case workdayNotListed:
			missing = append(missing, applyURL)
		default:
			gate.logf("%s: could not ask for stored posting %s; left as it is", host, path)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	if !proven {
		var err error
		if proven, err = workdayLookUpWorks(ctx, board, listed); err != nil {
			return nil, err
		}
	}
	if !proven {
		gate.logf("%s: a requisition search did not find a posting the board lists; %d stored postings missing from the search left as they are", host, len(missing))
		return out, nil
	}
	for _, applyURL := range missing {
		known.MarkGone(applyURL)
	}
	gate.logf("%s: %d stored postings are no longer listed", host, len(missing))
	return out, nil
}

type workdayLookUpResult int

const (
	workdayUnknown workdayLookUpResult = iota
	workdayListed
	workdayNotListed
)

var workdayCopySuffix = regexp.MustCompile(`-\d{1,2}$`)

// workdayRequisitions are the texts to search for to find the posting at
// externalPath, likeliest first. The path ends in "_" and the requisition
// number ("..._JR113335"); a second posting of the same requisition gets
// "-1" after it. No number, no search.
func workdayRequisitions(externalPath string) []string {
	i := strings.LastIndex(externalPath, "_")
	if i < 0 {
		return nil
	}
	id := externalPath[i+1:]
	if id == "" || strings.ContainsAny(id, "/ ") || !strings.ContainsAny(id, "0123456789") {
		return nil
	}
	if base := workdayCopySuffix.ReplaceAllString(id, ""); base != id && strings.ContainsAny(base, "0123456789") {
		return []string{base, id}
	}
	return []string{id}
}

// workdayFirstPage is the first page of one search. list is false when the
// answer holds no list of postings: such an answer says nothing about the
// board, least of all that it is empty.
func workdayFirstPage(ctx context.Context, board WorkdayBoard, search string) (postings []any, list bool, err error) {
	page, err := workdayJSON(ctx, WorkdayJobsURL(board), fetch.Options{Method: "POST",
		Body: string(jsjson.Marshal(jsObject("appliedFacets", jsObject(), "limit", workdayPageSize, "offset", 0, "searchText", search)))})
	if err != nil {
		return nil, false, err
	}
	postings, list = get(page, "jobPostings").([]any)
	return postings, list, nil
}

// workdayRequisitionPart is the end of a path after its last "_": the
// requisition number with the "-1" of a second posting, if it has one.
func workdayRequisitionPart(externalPath string) string {
	if len(workdayRequisitions(externalPath)) == 0 {
		return ""
	}
	return externalPath[strings.LastIndex(externalPath, "_")+1:]
}

// workdayLookUp asks the board for one posting by its requisition number.
//
// The path before the number is made from the location and the title, so it
// changes when an employer edits either. A result with the same requisition
// part is therefore the same posting, still listed, whatever the rest of
// its path says; it is returned as it is listed now. The part is compared
// whole, so the first posting of a requisition does not stand in for its
// closed "-1" copy.
//
// workdayNotListed means every answer was a whole list without the posting.
func workdayLookUp(ctx context.Context, board WorkdayBoard, externalPath string) (any, workdayLookUpResult, error) {
	ids := workdayRequisitions(externalPath)
	if len(ids) == 0 {
		return nil, workdayUnknown, nil
	}
	part := workdayRequisitionPart(externalPath)
	undecided := false
	for _, id := range ids {
		results, list, err := workdayFirstPage(ctx, board, id)
		if err != nil {
			return nil, workdayUnknown, err
		}
		var edited any
		for _, p := range results {
			if workdayPath(p) == externalPath {
				return p, workdayListed, nil
			}
			if edited == nil && workdayRequisitionPart(workdayPath(p)) == part {
				edited = p
			}
		}
		if edited != nil {
			return edited, workdayListed, nil
		}
		// Not a list, or a full page: not the whole answer.
		undecided = undecided || !list || len(results) >= workdayPageSize
	}
	if undecided {
		return nil, workdayUnknown, nil
	}
	return nil, workdayNotListed, nil
}

// workdayLookUpWorks tests the requisition search on a posting the board
// lists right now: one a search just returned, or else the first of the
// board itself. Before a posting is called gone because that search does
// not find it, the search has to find one that is there. A board that
// lists nothing at all needs no test.
func workdayLookUpWorks(ctx context.Context, board WorkdayBoard, listed map[string]any) (bool, error) {
	live := ""
	for path := range listed {
		if len(workdayRequisitions(path)) > 0 && (live == "" || path < live) {
			live = path
		}
	}
	if live == "" {
		first, list, err := workdayFirstPage(ctx, board, "")
		if err != nil || !list {
			return false, err
		}
		if len(first) == 0 {
			return true, nil
		}
		for _, p := range first {
			if path := workdayPath(p); len(workdayRequisitions(path)) > 0 {
				live = path
				break
			}
		}
		if live == "" {
			return false, nil
		}
	}
	_, found, err := workdayLookUp(ctx, board, live)
	return found == workdayListed, err
}
