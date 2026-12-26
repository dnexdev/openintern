package ats

import (
	"regexp"
	"strings"
	"testing"

	"github.com/dnexdev/openintern/internal/state/jsjson"
)

func mustJSON(t *testing.T, s string) any {
	t.Helper()
	v, err := jsjson.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func mustArray(t *testing.T, s string) []any {
	t.Helper()
	return mustJSON(t, s).([]any)
}

func TestTeslaState(t *testing.T) {
	state := mustJSON(t, `{
		"sites": {"1": "Fremont, California", "2": "Austin, Texas"},
		"listings": [
			{"id": 233415, "t": "Internship, Software Engineer", "sid": "1", "d": "Build cars"},
			{"id": "99", "title": "Staff Engineer", "l": "Remote"}
		]}`)
	jobs := ParseTeslaCareersState(state)
	if len(jobs) != 2 {
		t.Fatalf("%d jobs", len(jobs))
	}
	j := jobs[0]
	if j.ExternalID != "233415" || j.Title != "Internship, Software Engineer" ||
		strings.Join(j.Locations, "|") != "Fremont, California" ||
		j.ApplyURL != "https://www.tesla.com/careers/search/job/233415" {
		t.Fatalf("%+v", j)
	}
}

func TestEightfoldMapping(t *testing.T) {
	b := ParseEightfoldToken("microsoft|ai")
	if b.Domain != "microsoft.com" || b.TitleFilter == nil {
		t.Fatalf("%+v", b)
	}
	jobs := MapEightfoldPositions(mustArray(t, `[
		{"id": 1970393556951950, "name": "Software Engineer: AI/ML & LLM Intern Opportunities",
		 "locations": ["United States, Washington, Redmond"], "positionUrl": "/careers/job/1970393556951950",
		 "postedTs": 1785740400, "department": "Software Engineering"},
		{"id": 99, "name": "Account Management INTERN", "locations": ["Germany"], "positionUrl": "/careers/job/99"}
	]`), b)
	if len(jobs) != 1 || jobs[0].ExternalID != "1970393556951950" || !regexp.MustCompile(`1970393556951950`).MatchString(jobs[0].ApplyURL) {
		t.Fatalf("%+v", jobs)
	}
	if jobs[0].PostedAt == nil || *jobs[0].PostedAt != "2026-08-03T07:00:00.000Z" {
		t.Fatalf("postedTs is seconds: %v", jobs[0].PostedAt)
	}
}

func TestDeshawNextData(t *testing.T) {
	jobs := ParseDeshawNextData(mustJSON(t, `{"props": {"pageProps": {"internships": [{
		"office": [{"name": "New York"}],
		"data": {"id": 5894, "displayName": "Software Developer Intern (New York) – Summer 2027",
		         "jobUrl": "Software-Developer-Intern-New-York-Summer-2027-5894", "jobDescription": "<p>Write code</p>"}}]}}}`))
	if jobs[0].ExternalID != "5894" || jobs[0].ApplyURL != "https://www.deshaw.com/careers/Software-Developer-Intern-New-York-Summer-2027-5894" {
		t.Fatalf("%+v", jobs[0])
	}
}

// Port of ats.test.ts (its inline mappers are exercised through the real
// adapters in fixtures_test.go).
func TestWorkdayLocationCount(t *testing.T) {
	if !WorkdayLocationCount("3 Locations") || !WorkdayLocationCount("2 locations") || WorkdayLocationCount("Santa Clara, CA") {
		t.Fatal("Workday location-count placeholder")
	}
}

func TestIsProprietary(t *testing.T) {
	if !IsProprietary("tesla") || !IsProprietary("x") || IsProprietary("greenhouse") || IsProprietary("workday") {
		t.Fatal("IsProprietary")
	}
}
