package ats

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/dnexdev/openintern/internal/fetch"
)

// workdayBoardStub answers every search with the same three postings and
// serves a detail page per posting, recording which were asked for.
type workdayBoardStub struct {
	mu      sync.Mutex
	details []string
}

func (s *workdayBoardStub) RoundTrip(req *http.Request) (*http.Response, error) {
	body := ""
	switch {
	case req.Method == http.MethodPost:
		body = `{"total":3,"jobPostings":[
			{"title":"Software Engineering Intern","externalPath":"/job/Toronto/SWE-Intern_R1","locationsText":"Toronto"},
			{"title":"Marketing Intern","externalPath":"/job/Toronto/Marketing-Intern_R2","locationsText":"Toronto"},
			{"title":"Senior Staff Engineer","externalPath":"/job/Toronto/Staff_R3","locationsText":"Toronto"}]}`
	default:
		s.mu.Lock()
		s.details = append(s.details, req.URL.Path)
		s.mu.Unlock()
		body = `{"jobPostingInfo":{"id":"detail-id","jobDescription":"<p>Build compilers.</p>","postedOn":"2026-11-30"}}`
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func TestWorkdaySkipsDetailsOfRejectedTitles(t *testing.T) {
	stub := &workdayBoardStub{}
	ctx := withoutPacing(fetch.WithRoundTripper(context.Background(), stub))
	jobs, err := Fetch(ctx, "workday", "acme|wd1|Careers")
	if err != nil {
		t.Fatal(err)
	}
	if len(stub.details) != 1 || !strings.HasSuffix(stub.details[0], "/SWE-Intern_R1") {
		t.Fatalf("detail requests %v, want only the intern posting", stub.details)
	}
	if len(jobs) != 2 {
		t.Fatalf("%d jobs, want the two internship titles (a rejected one still counts as fetched)", len(jobs))
	}
	if jobs[0].ExternalID != "detail-id" || jobs[0].Description != "Build compilers." {
		t.Errorf("intern job = %q %q, want its details", jobs[0].ExternalID, jobs[0].Description)
	}
	if jobs[1].ExternalID != "/job/Toronto/Marketing-Intern_R2" || jobs[1].Description != "" {
		t.Errorf("rejected job = %q %q, want the path id and no description", jobs[1].ExternalID, jobs[1].Description)
	}
}
