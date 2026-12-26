package ingest

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dnexdev/openintern/internal/ats"
	"github.com/dnexdev/openintern/internal/classify"
	"github.com/dnexdev/openintern/internal/fetch"
	"github.com/dnexdev/openintern/internal/model"
	"github.com/dnexdev/openintern/internal/registry"
)

// skipBoard is a SmartRecruiters or Rippling board with three postings:
// u0 is no longer an internship; u1 is one that needs its description to be
// classified, and its detail request fails; u2 is one with a detail. u3 is
// not listed any more.
type skipBoard struct {
	ats     string
	mu      sync.Mutex
	details []string
}

func (b *skipBoard) RoundTrip(req *http.Request) (*http.Response, error) {
	titles := map[string]string{"u0": "Senior Software Engineer", "u1": "Engineering Intern", "u2": "Backend Software Engineering Intern"}
	path := req.URL.Path
	status, body := 200, ""
	switch {
	case strings.HasSuffix(path, "/postings"):
		body = fmt.Sprintf(`{"content":[{"id":"u0","uuid":"u0","name":%q},{"id":"u1","uuid":"u1","name":%q},{"id":"u2","uuid":"u2","name":%q}]}`,
			titles["u0"], titles["u1"], titles["u2"])
	case strings.HasSuffix(path, "/jobs"):
		body = fmt.Sprintf(`[{"uuid":"u0","name":%q},{"uuid":"u1","name":%q},{"uuid":"u2","name":%q}]`, titles["u0"], titles["u1"], titles["u2"])
	default:
		id := path[strings.LastIndex(path, "/")+1:]
		b.mu.Lock()
		b.details = append(b.details, id)
		b.mu.Unlock()
		switch {
		case id == "u1":
			status = 404
		case b.ats == "smartrecruiters":
			body = fmt.Sprintf(`{"id":%q,"uuid":%q,"name":%q,"jobAd":{"sections":{"jobDescription":{"text":"Build compilers this summer."}}}}`, id, id, titles[id])
		default:
			body = fmt.Sprintf(`{"uuid":%q,"name":%q,"description":{"role":"Build compilers this summer."}}`, id, titles[id])
		}
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

// The adapters skip the detail request of a title the classifier rejects.
// A stored job whose title stops passing is still retired, one whose detail
// request fails is still kept, and one gone from the board is still retired.
func TestSkippedDetailsAndRetirement(t *testing.T) {
	for _, source := range []string{"smartrecruiters", "rippling"} {
		t.Run(source, func(t *testing.T) {
			board := &skipBoard{ats: source}
			raw, err := ats.Fetch(fetch.WithRoundTripper(context.Background(), board), source, "acme")
			if err != nil {
				t.Fatal(err)
			}
			sort.Strings(board.details)
			if !reflect.DeepEqual(board.details, []string{"u1", "u2"}) {
				t.Fatalf("detail requests %v, want u1 and u2 only", board.details)
			}

			now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
			var existing []ExistingJob
			for _, id := range []string{"u0", "u1", "u2", "u3"} {
				existing = append(existing, ExistingJob{ID: "job-" + id, ExternalJobID: id, IsActive: true,
					Fingerprint: classify.JobFingerprint("c1", source, id), FirstSeenAt: now.AddDate(0, 0, -3)})
			}
			plan := PlanCompanyRun(PlanInput{
				Company:       PlanCompany{ID: "c1", Slug: "acme", ATS: source},
				Raw:           raw,
				Existing:      existing,
				Now:           now,
				CheckApplyURL: func(string, string) registry.ApplyCheck { return registry.ApplyCheck{OK: true} },
			})
			if !reflect.DeepEqual(plan.RetireIDs, []string{"job-u0", "job-u3"}) {
				t.Errorf("retired %v, want the job whose title stopped passing (u0) and the one gone from the board (u3)", plan.RetireIDs)
			}
			if len(plan.Upserts) != 1 || plan.Upserts[0].ExternalJobID != "u2" || plan.Upserts[0].FirstSeenAt != existing[2].FirstSeenAt {
				t.Errorf("upserts %+v, want the stored u2 only", plan.Upserts)
			}
			if plan.Funnel.Fetched != 3 || plan.Funnel.InternshipTitle != 2 {
				t.Errorf("funnel %+v, want 3 fetched and 2 internship titles", plan.Funnel)
			}
			if !strings.HasSuffix(plan.Run.Error, "description_missing=1") {
				t.Errorf("run note %q, want only the failed detail counted as a missing description", plan.Run.Error)
			}
		})
	}
}

// A posting whose title the classifier rejects whatever the description
// says is not a missing description: the adapters do not ask for one. Only
// a description that could decide something counts.
func TestDescriptionMissingCountsOnlyUsableDescriptions(t *testing.T) {
	raw := []model.NormalizedJob{
		{ExternalID: "a", Title: "Planner Intern"},                              // rejected for naming no role
		{ExternalID: "b", Title: "Senior Software Engineer"},                    // fails the gate
		{ExternalID: "c", Title: "Engineering Intern"},                          // its description decides
		{ExternalID: "d", Title: "Software Engineering Intern"},                 // kept on its title; excerpt lost
		{ExternalID: "e", Title: "Technology Intern", Description: "Marketing"}, // has one
	}
	plan := PlanCompanyRun(PlanInput{
		Company: PlanCompany{ID: "c1", Slug: "acme", ATS: "smartrecruiters"}, Raw: raw,
		Now:           time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
		CheckApplyURL: func(string, string) registry.ApplyCheck { return registry.ApplyCheck{OK: true} },
	})
	if !strings.HasSuffix(plan.Run.Error, "tech=1 upserted=1 description_missing=2") {
		t.Errorf("run note %q, want the generic title and the kept one counted, not the rejected ones", plan.Run.Error)
	}
}

// What the plan makes of a stored job whose posting now has a title
// rejected for naming no role. The adapters ask for that posting's detail,
// so the plan is handed one of three things, and must not retire on the
// title alone:
//
//   - a description: rejected, retired;
//   - no description (the request failed): unverified, kept;
//   - nothing at all (gone from the board): retired.
func TestStoredJobWithARejectedTitleNeedsItsDetail(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	var existing []ExistingJob
	for _, id := range []string{"loaded", "failed", "gone"} {
		existing = append(existing, ExistingJob{ID: "job-" + id, ExternalJobID: id, IsActive: true,
			Fingerprint: classify.JobFingerprint("c1", "smartrecruiters", id), FirstSeenAt: now.AddDate(0, 0, -3)})
	}
	raw := []model.NormalizedJob{
		{ExternalID: "loaded", Title: "Planner Intern", Description: "Plan software releases with the backend team."},
		{ExternalID: "failed", Title: "Planner Intern"},
		{ExternalID: "other", Title: "Software Engineering Intern"},
	}
	if !classify.TitleRejected("Planner Intern") || !classify.PassesInternshipTitleGate("Planner Intern") {
		t.Fatal(`"Planner Intern" should pass the gate and be rejected for naming no role`)
	}
	plan := PlanCompanyRun(PlanInput{
		Company: PlanCompany{ID: "c1", Slug: "acme", ATS: "smartrecruiters"}, Raw: raw, Existing: existing, Now: now,
		CheckApplyURL: func(string, string) registry.ApplyCheck { return registry.ApplyCheck{OK: true} },
	})
	if !reflect.DeepEqual(plan.RetireIDs, []string{"job-loaded", "job-gone"}) {
		t.Errorf("retired %v, want the job whose description loaded and the one gone, not the one whose detail failed", plan.RetireIDs)
	}
}
