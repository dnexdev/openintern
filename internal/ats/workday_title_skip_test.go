package ats

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/dnexdev/openintern/internal/classify"
	"github.com/dnexdev/openintern/internal/model"
)

var (
	wdPlanner = wdPosting{title: "Planner Intern", req: "JR91001"}
	wdSummer  = wdPosting{title: "Summer Internship", req: "JR91002"}
	wdGeneric = wdPosting{title: "Engineering Intern", req: "JR91003"}
	wdMarket  = wdPosting{title: "Marketing Intern", req: "JR91004"}
)

// detailsOf is the paths of the detail requests made, sorted.
func detailsOf(b *wdBoard) (out []string) {
	for _, r := range b.requests {
		if path, ok := strings.CutPrefix(r, "GET "); ok {
			out = append(out, path[strings.Index(path, "/job/"):])
		}
	}
	slices.Sort(out)
	return out
}

func wdPaths(ps ...wdPosting) (out []string) {
	for _, p := range ps {
		out = append(out, p.path())
	}
	slices.Sort(out)
	return out
}

// An internship title that passes the title gate and names no role is
// rejected whatever its description says, so its detail is not asked for.
// A generic title still is: its description decides.
func TestWorkdaySkipsDetailsOfTitlesNamingNoRole(t *testing.T) {
	for _, p := range []wdPosting{wdPlanner, wdSummer} {
		if !classify.PassesInternshipTitleGate(p.title) || !classify.TitleRejected(p.title) {
			t.Fatalf("%q should pass the gate and be rejected on its title", p.title)
		}
	}
	board := wdWith(60, map[int]wdPosting{3: wdInternA, 5: wdPlanner, 7: wdGeneric, 9: wdMarket, 11: wdSummer})
	ctx, _ := wdCtx(board)
	jobs, err := Fetch(ctx, "workday", wdToken)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := detailsOf(board), wdPaths(wdInternA, wdGeneric); !slices.Equal(got, want) {
		t.Errorf("detail requests %v, want %v", got, want)
	}
	if len(jobs) != 5 {
		t.Fatalf("%d postings, want the five internship titles (a rejected one still counts as fetched)", len(jobs))
	}
	for _, j := range jobs {
		read := j.Title == wdInternA.title || j.Title == wdGeneric.title
		if read != (j.Description != "") || read != strings.HasPrefix(j.ExternalID, "id-") {
			t.Errorf("%q: id %q, description %q; want details exactly for the titles the classifier may keep", j.Title, j.ExternalID, j.Description)
		}
	}
	lists, details := board.count()
	t.Logf("%d list requests, %d detail requests for %d internship titles", lists, details, len(jobs))

	// With every detail loaded: the same postings in the same order.
	every := wdWith(60, map[int]wdPosting{3: wdInternA, 5: wdPlanner, 7: wdGeneric, 9: wdMarket, 11: wdSummer})
	ctx, _ = wdCtx(every)
	all, err := Fetch(withAllDetails(ctx), "workday", wdToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, n := every.count(); n != 5 || !slices.Equal(titles(all), titles(jobs)) {
		t.Errorf("with every detail: %d detail requests, titles %q; want 5 and %q", n, titles(all), titles(jobs))
	}
}

// A board that refuses the detail of a posting nothing would keep is no
// longer failed by it: the request is not made. A refused detail the
// classifier needs still fails the board.
func TestWorkdayRefusedDetailNobodyNeedsDoesNotFailTheBoard(t *testing.T) {
	refuse := func(b *wdBoard, p wdPosting) {
		b.refuse = func(int, string) int {
			if b.requests[len(b.requests)-1] == "GET /wday/cxs/acme/Careers"+p.path() {
				return 429
			}
			return 0
		}
	}
	board := wdWith(60, map[int]wdPosting{3: wdInternA, 5: wdPlanner})
	refuse(board, wdPlanner)
	ctx, _ := wdCtx(board)
	jobs, err := Fetch(ctx, "workday", wdToken)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("%d postings, err %v; want the board read without the detail it would have been refused", len(jobs), err)
	}
	board = wdWith(60, map[int]wdPosting{3: wdInternA, 5: wdPlanner})
	refuse(board, wdInternA)
	ctx, _ = wdCtx(board)
	if _, err := Fetch(ctx, "workday", wdToken); err == nil {
		t.Fatal("a refused detail of a posting the classifier keeps did not fail the board")
	}
}

// A posting a stored job stands on keeps its detail request, at the stored
// link or at the link the board lists it under now.
func TestWorkdayStoredPostingKeepsItsDetailRequest(t *testing.T) {
	moved := wdPosting{title: "Planner Intern", req: "JR91005", slug: "Software Engineering Intern"}
	was := moved
	was.place = "Ottawa"
	for name, tc := range map[string]struct {
		known *model.KnownPostings
		want  []string
	}{
		"nothing stored":          {model.NewKnownPostings(nil), wdPaths(wdInternA)},
		"stored at its link":      {model.NewKnownPostings([]string{wdApplyURL(wdPlanner)}, "id-"+wdPlanner.req), wdPaths(wdInternA, wdPlanner)},
		"stored under its path":   {model.NewKnownPostings(nil, wdSummer.path()), wdPaths(wdInternA, wdSummer)},
		"stored at an older link": {model.NewKnownPostings([]string{wdApplyURL(was)}, "id-"+moved.req), wdPaths(wdInternA, moved)},
		"title fails the gate":    {model.NewKnownPostings([]string{wdApplyURL(wdMarket)}, "id-"+wdMarket.req), wdPaths(wdInternA)},
	} {
		t.Run(name, func(t *testing.T) {
			board := wdWith(60, map[int]wdPosting{3: wdInternA, 5: wdPlanner, 9: wdMarket, 11: wdSummer, 13: moved})
			ctx, _ := wdCtx(board)
			if _, err := Fetch(model.WithKnownPostings(ctx, tc.known), "workday", wdToken); err != nil {
				t.Fatal(err)
			}
			if got := detailsOf(board); !slices.Equal(got, tc.want) {
				t.Errorf("detail requests %v, want %v", got, tc.want)
			}
		})
	}
}

// Whole ingests on a board whose employer renames a stored internship to a
// title rejected for naming no role. The job is judged on its detail, as
// before: retired when the detail loads, kept as unverified while the
// detail request fails. Each day the active jobs are the ones a run that
// loads every detail keeps. A posting with such a title that was never
// stored is never asked for.
func TestWorkdayRenamedStoredInternshipIsJudgedOnItsDetail(t *testing.T) {
	everyDetail := func(ctx context.Context, ats, token string) ([]model.NormalizedJob, error) {
		return Fetch(withAllDetails(ctx), ats, token)
	}
	rest := []string{wdInternD.title, wdYearAt.title, wdCoop.title}
	for name, rename := range map[string]func(*wdPosting){
		// The link is made from the title, so it changes with it.
		"new link":  func(p *wdPosting) { p.title = "Planner Intern" },
		"same link": func(p *wdPosting) { p.slug, p.title = p.title, "Planner Intern" },
	} {
		t.Run(name, func(t *testing.T) {
			skip, every := newWdWorld(t), newWdWorldWith(t, "", everyDetail)
			renamed := wdInternA
			rename(&renamed)
			fails := false
			for _, w := range []*wdWorld{skip, every} {
				w.grow(470)
				w.board.postings = append([]wdPosting{wdPlanner}, w.board.postings...)
				w.edit(wdInternA, rename)
				w.board.refuse = func(int, string) int {
					if fails && w.board.requests[len(w.board.requests)-1] == "GET /wday/cxs/acme/Careers"+renamed.path() {
						return 404
					}
					return 0
				}
			}
			requests := 0
			for day, tc := range []struct {
				fails  bool
				active []string
			}{
				{true, wdAllFour}, // the detail request fails: unverified, kept
				{true, wdAllFour},
				{false, rest}, // it loads: rejected on a description, retired
				{false, rest},
			} {
				fails = tc.fails
				sum, sumEvery := skip.run(false), every.run(false)
				if len(sum.Failures) != 0 || len(sumEvery.Failures) != 0 {
					t.Fatalf("day %d: failures %v, %v", day+1, sum.Failures, sumEvery.Failures)
				}
				if got := skip.active(); !slices.Equal(got, tc.active) {
					t.Errorf("day %d: active %q, want %q", day+1, got, tc.active)
				}
				if got, want := skip.active(), every.active(); !slices.Equal(got, want) {
					t.Errorf("day %d: active %q, but %q when every detail is loaded", day+1, got, want)
				}
				details := detailsOf(skip.board)
				requests += len(details)
				if slices.Contains(details, wdPlanner.path()) {
					t.Errorf("day %d: the detail of a posting never stored, with a rejected title, was asked for", day+1)
				}
				// Asked for while a stored job stands on it, not after.
				if asked, stored := slices.Contains(details, renamed.path()), day < 3; asked != stored {
					t.Errorf("day %d: detail of the renamed posting asked for: %v, want %v", day+1, asked, stored)
				}
			}
			t.Logf("%d detail requests over four days", requests)
		})
	}
}

// The one stored job the skip is known to treat otherwise. Its posting has
// no requisition number in its link, so when the employer renames it the
// adapter cannot tell that the posting under the new link is the stored
// one. With a title rejected for naming no role, that posting's detail is
// not asked for, and the detail was what carried the stored id. The job is
// then no longer retired in that run: it is left as a job the search did
// not return, not seen again, and ended by the last-seen sweep. Later than
// before, never earlier.
func TestWorkdayRenamedPostingWithoutARequisitionNumberWaitsForTheSweep(t *testing.T) {
	w := newWdWorld(t)
	plain := wdPosting{title: "Backend Engineering Intern"}
	w.board.postings = append([]wdPosting{plain}, w.board.postings...)
	w.run(true)
	if len(workdayRequisitions(plain.path())) != 0 || !slices.Contains(w.active(), plain.title) {
		t.Fatalf("active %q, want the posting without a requisition number stored", w.active())
	}
	w.grow(470)
	w.edit(plain, func(p *wdPosting) { p.title = "Planner Intern" })
	for run := 1; run <= 3; run++ {
		sum := w.run(false)
		if sum.JobsDeactivated != 0 || len(sum.Failures) != 0 || !slices.Contains(w.active(), plain.title) {
			t.Fatalf("run %d: retired %d, failures %v, active %q; want the job left as it is", run, sum.JobsDeactivated, sum.Failures, w.active())
		}
		if w.seenToday(plain.title) {
			t.Fatalf("run %d: the renamed posting counts as seen, so the sweep would never end it", run)
		}
		if got := detailsOf(w.board); slices.ContainsFunc(got, func(path string) bool { return strings.Contains(path, "Planner") }) {
			t.Fatalf("run %d: detail requests %v, want none for the renamed posting", run, got)
		}
	}
}
