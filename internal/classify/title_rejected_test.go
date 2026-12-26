package classify

import (
	"encoding/json"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

// isTechInternshipBefore is IsTechInternship as it was written before the
// title tests moved into judgeTitle, kept here word for word as the answer
// the new code is checked against.
func isTechInternshipBefore(title string, description ...string) bool {
	if !PassesInternshipTitleGate(title) {
		return false
	}
	if len(ExtractRoles(title)) > 0 {
		return true
	}
	descriptionText := ""
	if len(description) != 0 {
		descriptionText = description[0]
	}
	return genericTechTitleRE.MatchString(title) && len(ExtractRoles("", descriptionText)) > 0
}

// hardDescriptions are descriptions written to get a posting accepted: one
// for every role, the generic engineering words, whole accepted titles,
// and what is left of HTML. The empty ones are what a skipped detail
// leaves behind.
var hardDescriptions = []string{
	"", " ", "\n\t\u00a0", "\ufeff",
	"full stack", "Full-Stack developer", "frontend", "front end", "React", "next.js", "web developer",
	"backend", "back-end", "distributed systems", "api engineer",
	"machine learning", "ML", "AI", "deep learning", "LLM", "NLP", "computer vision", "applied scientist",
	"data science", "data engineer", "analytics", "business intelligence",
	"mobile", "iOS", "Android", "flutter", "security", "cyber", "privacy engineer",
	"devops", "SRE", "site reliability", "infrastructure", "platform engineer", "cloud engineer",
	"hardware", "firmware", "embedded", "FPGA", "robotics", "electrical engineer",
	"quant", "quantitative", "product manager", "technical product", "PM", "product intern",
	"research engineer", "software research", "software", "SWE", "SDE", "developer", "programming",
	"engineering", "engineer", "technical", "technology", "computer science", "computing", "systems",
	"Engineering Intern", "Technology Internship", "Intern, Engineering", "Computer Science Co-op",
	"Software Engineer Intern", "Software Engineering Internship", "Machine Learning Co-op",
	"intern", "internship", "co-op", "coop", "apprentice", "campus software intern", "year at acme",
	"This is a software engineering internship. You will build backend systems in Go with the data team.",
	"We are hiring a Software Engineer Intern (Summer 2027) to work on machine learning infrastructure.",
	"software software software software software software software software software software",
	"<p>software</p>", "<br>developer<br/>", "&nbsp;software&nbsp;", "&lt;b&gt;software&lt;/b&gt;",
	"<script>software</script>", "<style>.software{}</style>", "<li>Backend</li><li>Frontend</li>",
	"<div class=\"software\">", "software&amp;hardware", "&#115;oftware", "</p>", "<p>", "&nbsp;",
	"![software](data:image/png;base64,AAAA)", "SOFTWARE", "Software\x00", "\xffsoftware",
	"\u017foftware", "\u0130ML", "日本 software エンジニア",
}

// recordedTitlesAndDescriptions are the distinct titles and descriptions of
// the classifier's recorded cases.
func recordedTitlesAndDescriptions(t *testing.T) (titles, descriptions []string) {
	t.Helper()
	var golden struct {
		Cases []struct {
			Input classifierGoldenInput `json:"input"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(readMaybeGzip(t, "testdata/goldens.json.gz"), &golden); err != nil {
		t.Fatal(err)
	}
	seenTitle, seenDescription := map[string]bool{}, map[string]bool{}
	for _, c := range golden.Cases {
		if !seenTitle[c.Input.Title] {
			seenTitle[c.Input.Title] = true
			titles = append(titles, c.Input.Title)
		}
		if !seenDescription[c.Input.Description] {
			seenDescription[c.Input.Description] = true
			descriptions = append(descriptions, c.Input.Description)
		}
	}
	if len(golden.Cases) < 6000 || len(titles) < 5000 || len(descriptions) < 700 {
		t.Fatalf("classifier corpus went missing: %d cases, %d titles, %d descriptions", len(golden.Cases), len(titles), len(descriptions))
	}
	return titles, descriptions
}

// eachTitle calls check for every title, on as many goroutines as there are
// processors, and adds up what the calls return.
func eachTitle(titles []string, check func(i int, title string) (kind, pairs int)) (kinds [4]int, pairs int) {
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	workers := runtime.GOMAXPROCS(0)
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var k [4]int
			n := 0
			for i := w; i < len(titles); i += workers {
				kind, p := check(i, titles[i])
				k[kind]++
				n += p
			}
			mu.Lock()
			for i := range k {
				kinds[i] += k[i]
			}
			pairs += n
			mu.Unlock()
		}()
	}
	wg.Wait()
	return kinds, pairs
}

// allTitles are the recorded titles, then a few by hand: titles[:real].
// Generated ones follow.
func allTitles(t *testing.T) (titles []string, real int, recordedDescriptions, generatedDescriptions []string) {
	t.Helper()
	titles, recordedDescriptions = recordedTitlesAndDescriptions(t)
	titles = append(titles, "", " ", "Intern", "Internship", "Engineering Intern", "Planner Intern", "Summer Intern",
		"Marine and Shipping Intern", "Construction Inspection Internship", "Untitled")
	real = len(titles)
	generatedTitles, generatedDescriptions := generatedTexts(t)
	return append(titles, generatedTitles...), real, recordedDescriptions, generatedDescriptions
}

// TitleRejected(title) is true exactly when no description makes the
// posting a tech internship:
//
//   - a rejected recorded title is accepted with none of the recorded,
//     generated and hand-written descriptions, nor with itself as the
//     description; a rejected generated title with none of the hand-written
//     ones (every one with every one takes a minute and a half);
//   - a title that is not rejected is accepted with at least one of the
//     hand-written ones, so the skip is as wide as it can be;
//   - a title failing the gate is rejected, so nothing skipped before is
//     fetched now.
//
// The descriptions are a sample, however large. That no other description
// can do better is read off IsTechInternship: it looks at the description
// only under titleNeedsDescription.
func TestTitleRejectedMeansNoDescriptionHelps(t *testing.T) {
	titles, real, descriptions, generated := allTitles(t)
	descriptions = append(append(descriptions, generated...), hardDescriptions...)
	const gateFails, rejectedPastGate, needsDescription, accepted = 0, 1, 2, 3
	var realRejected atomic.Int64
	kinds, pairs := eachTitle(titles, func(i int, title string) (kind, pairs int) {
		descriptions := descriptions
		if i >= real {
			descriptions = hardDescriptions
		}
		gate := PassesInternshipTitleGate(title)
		if !TitleRejected(title) {
			if !gate {
				t.Errorf("%q fails the title gate and is not rejected", title)
			}
			tried := 0
			for _, description := range hardDescriptions {
				if tried++; IsTechInternship(title, description) {
					break
				}
				if tried == len(hardDescriptions) {
					t.Errorf("%q is not rejected on its title, yet no description made it a tech internship", title)
				}
			}
			if IsTechInternship(title) {
				return accepted, tried + 1
			}
			return needsDescription, tried + 1
		}
		if IsTechInternship(title) || IsTechInternship(title, title) {
			t.Errorf("%q is rejected on its title, and accepted with no description or with itself as one", title)
		}
		for _, description := range descriptions {
			if IsTechInternship(title, description) {
				t.Errorf("%q is rejected on its title, and accepted with the description %q", title, description)
			}
		}
		if i < real {
			realRejected.Add(1)
		}
		if gate {
			return rejectedPastGate, len(descriptions) + 2
		}
		return gateFails, len(descriptions) + 2
	})
	t.Logf("%d titles (%d recorded), %d descriptions, %d pairs: %d titles fail the gate, %d pass it and are rejected, %d need a description, %d are accepted on the title; %d recorded titles are rejected",
		len(titles), real, len(descriptions), pairs, kinds[gateFails], kinds[rejectedPastGate], kinds[needsDescription], kinds[accepted], realRejected.Load())
	if kinds[gateFails] < 1000 || kinds[rejectedPastGate] < 300 || kinds[needsDescription] < 50 || kinds[accepted] < 1000 || realRejected.Load() < 500 {
		t.Errorf("too few titles of one kind to tell: %v", kinds)
	}
}

// Moving the title tests into judgeTitle changed no answer: every recorded
// case, and every title with no description, an empty one and three that
// name a role, is classified as the code before did.
func TestIsTechInternshipAnswersAsBefore(t *testing.T) {
	var golden struct {
		Cases []struct {
			Input classifierGoldenInput `json:"input"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(readMaybeGzip(t, "testdata/goldens.json.gz"), &golden); err != nil {
		t.Fatal(err)
	}
	for _, c := range golden.Cases {
		if got, want := IsTechInternship(c.Input.Title, c.Input.Description), isTechInternshipBefore(c.Input.Title, c.Input.Description); got != want {
			t.Errorf("IsTechInternship(%q, %q) = %v, was %v", c.Input.Title, c.Input.Description, got, want)
		}
	}
	titles, _, _, _ := allTitles(t)
	eachTitle(titles, func(_ int, title string) (int, int) {
		if got, want := IsTechInternship(title), isTechInternshipBefore(title); got != want {
			t.Errorf("IsTechInternship(%q) = %v, was %v", title, got, want)
		}
		for _, description := range []string{"", "software", "<li>Backend</li>", "Engineering Intern", "This is a data science internship."} {
			if got, want := IsTechInternship(title, description), isTechInternshipBefore(title, description); got != want {
				t.Errorf("IsTechInternship(%q, %q) = %v, was %v", title, description, got, want)
			}
		}
		return 0, 0
	})
}

// The verdicts by name, on titles from real boards.
func TestTitleRejectedCases(t *testing.T) {
	for title, want := range map[string]bool{
		// Fail the gate.
		"Senior Software Engineer":     true,
		"Marketing Intern":             true,
		"Mechanical Engineering Co-op": true,
		// Pass the gate, name no role, and are not generic.
		"Planner Intern":                     true,
		"Summer Intern":                      true,
		"Marine and Shipping Intern":         true,
		"Construction Inspection Internship": true,
		"Research Intern":                    true,
		// Generic: the description decides.
		"Engineering Internship": false,
		"Technology Intern":      false,
		"Intern, Engineering":    false,
		// Name a role.
		"Software Engineer Intern":           false,
		"Research Intern - Machine Learning": false,
		"Data Science Co-op":                 false,
	} {
		if got := TitleRejected(title); got != want {
			t.Errorf("TitleRejected(%q) = %v, want %v", title, got, want)
		}
	}
}
