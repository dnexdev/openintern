package ingest

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dnexdev/openintern/internal/fetch"
	"github.com/dnexdev/openintern/internal/model"
	"github.com/dnexdev/openintern/internal/registry"
	"github.com/dnexdev/openintern/internal/state"
)

// The scenario runs ingest day after day with a fake fetcher, a fixed clock
// and fixed ids, and compares the sha256 of every state file, the summary
// JSON, the digest and the step summary after each day with
// testdata/expected.json.
//
//	empty       11 days from an empty state: registry sync, 2,178 postings on
//	            347 boards, refused/network/plain/manual-expired failures and
//	            a 4,900-character error, empty boards up to retirement,
//	            dropped postings, OPENINTERN_ONLY_SLUGS, enforce mode,
//	            skipped registry sync, auto-disable and recheck, outage gaps,
//	            the last-seen sweep, run retention and term staleness
//	state-real  2 days from internal/dump/testdata/state-real (existing jobs
//	            re-sighted, orphaned companies, odd timestamp spellings)
//
// Every input is a fixture: the boards (testdata/boards.json.gz), the days
// (testdata/scenarios.json) and the registry (testdata/registry.zip: the
// companies, Tier 1 list, apply hosts and aliases of data/ on 2026-12-25).
// An edit to data/ therefore leaves the hashes alone; TestLiveRegistryRuns
// is the test that reads today's registry.
//
// A day starts from the state the day before left, so the days of one
// scenario run in order; the two scenarios share nothing and run side by
// side.
//
// After an intended change in what ingest writes:
//
//	go test ./internal/ingest -run TestScenarioMatchesTypeScript -update
//
// rewrites expected.json. Set INGEST_DEBUG_DIR to keep each day's output
// for diffing. To move the scenario to the current registry, zip those five
// paths of data/ into testdata/registry.zip again and run with -update.

var update = flag.Bool("update", false, "rewrite testdata/expected.json from this run")

// scenarioNames is the order of expected.json.
var scenarioNames = []string{"empty", "state-real"}

var stateFiles = []string{state.CompaniesFile, state.JobsFile, state.LastSeenFile, state.RunsFile}

// outputFiles is what is hashed after each day, in expected.json's order.
var outputFiles = append(append([]string{}, stateFiles...), "summary.json", "digest.md", "step.md")

type scenarioDay struct {
	Now      string
	Env      map[string]string
	SkipSync bool
	Errors   map[string]struct {
		Kind    string
		Message string
		Status  int
	}
	Empty []string
	Drop  []string
}

type boardJob struct {
	ExternalID  string   `json:"externalId"`
	Title       string   `json:"title"`
	Locations   []string `json:"locations"`
	ApplyURL    string   `json:"applyUrl"`
	Excerpt     *string  `json:"excerpt"`
	PostedAt    *string  `json:"postedAt"`
	Description string   `json:"description"`
}

func readGz(t *testing.T, path string) []byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func fakeFetcher(boards map[string][]boardJob, day scenarioDay) Fetcher {
	empty, drop := map[string]bool{}, map[string]bool{}
	for _, k := range day.Empty {
		empty[k] = true
	}
	for _, e := range day.Drop {
		drop[e] = true
	}
	return func(ctx context.Context, ats, token string) ([]model.NormalizedJob, error) {
		key := ats + "\t" + token
		if e, ok := day.Errors[key]; ok {
			if e.Kind == "" {
				return nil, errors.New(e.Message)
			}
			return nil, &fetch.Failure{Kind: fetch.FailureKind(e.Kind), Message: e.Message, Status: e.Status}
		}
		if empty[key] {
			return nil, nil
		}
		var out []model.NormalizedJob
		for _, j := range boards[key] {
			if drop[j.ExternalID] {
				continue
			}
			out = append(out, model.NormalizedJob{ExternalID: j.ExternalID, Title: j.Title, Locations: j.Locations,
				ApplyURL: j.ApplyURL, Excerpt: j.Excerpt, PostedAt: j.PostedAt, Description: j.Description})
		}
		return out, nil
	}
}

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// scenario is everything the days of one scenario share. The scenarios run
// side by side; nothing in it is written after loading.
type scenario struct {
	name     string
	days     []scenarioDay
	boards   map[string][]boardJob
	reg      *registry.Registry
	expected []map[string]string // one per day: file name to sha256
}

// start fills dir with the state the scenario's first day starts from.
func (sc *scenario) start(t *testing.T, dir string) {
	t.Helper()
	if sc.name != "state-real" {
		return // an empty state
	}
	for _, f := range stateFiles {
		if err := os.WriteFile(filepath.Join(dir, f), readGz(t, filepath.Join("../dump/testdata/state-real", f+".gz")), 0o666); err != nil {
			t.Fatal(err)
		}
	}
}

// runDay loads the state in dir, runs day d over it, writes it back and
// returns every output file.
func (sc *scenario) runDay(t *testing.T, dir string, d int) map[string][]byte {
	t.Helper()
	day := sc.days[d]
	st, err := state.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	now, err := time.Parse(time.RFC3339Nano, day.Now)
	if err != nil {
		t.Fatal(err)
	}
	n := 0x10000000 + d*0x00100000
	if sc.name != "empty" {
		n += 0x40000000
	}
	// The company log is on, as in production: the recorded hashes show it
	// leaves state and summary as they were.
	var companyLog bytes.Buffer
	sum, err := Run(context.Background(), st, Options{
		CompanyLog:        &companyLog,
		Fetch:             fakeFetcher(sc.boards, day),
		Now:               now,
		NewID:             func() string { n++; return fmt.Sprintf("%x-0000-4000-8000-000000000000", n-1) },
		Registry:          sc.reg,
		SkipRegistrySync:  day.SkipSync,
		Only:              OnlySlugs(day.Env["OPENINTERN_ONLY_SLUGS"]),
		EnforceApplyHosts: day.Env["OPENINTERN_APPLY_HOSTS"] == "enforce",
	})
	if err != nil {
		t.Fatalf("day %d: %v", d, err)
	}
	if err := state.Write(dir, st); err != nil {
		t.Fatalf("day %d: %v", d, err)
	}
	if lines := bytes.Count(companyLog.Bytes(), []byte("\n")); lines != len(sum.Funnel) {
		t.Errorf("day %d: %d company log lines for %d fetched companies", d, lines, len(sum.Funnel))
	}
	got := map[string][]byte{
		"summary.json": sum.JSON(),
		"digest.md":    []byte(Digest(sum)),
		"step.md":      []byte(StepSummary(sum)),
	}
	for _, f := range stateFiles {
		if got[f], err = os.ReadFile(filepath.Join(dir, f)); err != nil {
			t.Fatalf("day %d: %v", d, err)
		}
	}
	if debug := os.Getenv("INGEST_DEBUG_DIR"); debug != "" {
		out := filepath.Join(debug, sc.name, fmt.Sprint(d))
		os.MkdirAll(out, 0o777)
		for f, b := range got {
			os.WriteFile(filepath.Join(out, f), b, 0o666)
		}
	}
	return got
}

func loadScenarios(t *testing.T) []*scenario {
	t.Helper()
	var boards map[string][]boardJob
	if err := json.Unmarshal(readGz(t, "testdata/boards.json.gz"), &boards); err != nil {
		t.Fatal(err)
	}
	var days map[string][]scenarioDay
	var expected map[string][]map[string]string
	for path, dst := range map[string]any{"testdata/scenarios.json": &days, "testdata/expected.json": &expected} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, dst); err != nil {
			t.Fatal(err)
		}
	}
	zr, err := zip.OpenReader("testdata/registry.zip")
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	reg, err := registry.Load(zr)
	if err != nil {
		t.Fatal(err)
	}
	if len(days) != len(scenarioNames) {
		t.Fatalf("scenarios.json has %d scenarios, want %v", len(days), scenarioNames)
	}
	var out []*scenario
	for _, name := range scenarioNames {
		if len(days[name]) == 0 {
			t.Fatalf("scenario %s has no days", name)
		}
		out = append(out, &scenario{name: name, days: days[name], boards: boards, reg: reg, expected: expected[name]})
	}
	return out
}

func TestScenarioMatchesTypeScript(t *testing.T) {
	scenarios := loadScenarios(t)
	if *update {
		updateExpected(t, scenarios)
		return
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			if len(sc.expected) != len(sc.days) {
				t.Fatalf("expected.json has %d days, scenarios.json %d: rerun with -update", len(sc.expected), len(sc.days))
			}
			dir := t.TempDir()
			sc.start(t, dir)
			for d := range sc.days {
				got := sc.runDay(t, dir, d)
				bad := false
				for _, f := range outputFiles {
					if shaHex(got[f]) != sc.expected[d][f] {
						t.Errorf("day %d (%s): %s differs from testdata/expected.json", d, sc.days[d].Now, f)
						bad = true
					}
				}
				if bad {
					t.Fatal("if the change is intended, rerun with -update; INGEST_DEBUG_DIR keeps each day's output")
				}
			}
		})
	}
}

// updateExpected runs every day of every scenario and rewrites
// expected.json.
func updateExpected(t *testing.T, scenarios []*scenario) {
	var out bytes.Buffer
	out.WriteString("{\n")
	for i, sc := range scenarios {
		dir := t.TempDir()
		sc.start(t, dir)
		fmt.Fprintf(&out, " %q: [\n", sc.name)
		for d := range sc.days {
			got := sc.runDay(t, dir, d)
			out.WriteString("  {\n")
			for k, f := range outputFiles {
				fmt.Fprintf(&out, "   %q: %q", f, shaHex(got[f]))
				if k+1 < len(outputFiles) {
					out.WriteString(",")
				}
				out.WriteString("\n")
			}
			out.WriteString("  }")
			if d+1 < len(sc.days) {
				out.WriteString(",")
			}
			out.WriteString("\n")
		}
		out.WriteString(" ]")
		if i+1 < len(scenarios) {
			out.WriteString(",")
		}
		out.WriteString("\n")
	}
	out.WriteString("}\n")
	if err := os.WriteFile("testdata/expected.json", out.Bytes(), 0o666); err != nil {
		t.Fatal(err)
	}
	t.Log("rewrote testdata/expected.json")
}

// The scenario reads a frozen registry, so this is the test that puts
// today's data/ through a run: every company becomes a company record, every
// board of every active company is asked for once, and what comes out is a
// state that can be written and read back.
func TestLiveRegistryRuns(t *testing.T) {
	reg := registry.Default()
	want := map[string]int{}
	active := 0
	for _, c := range reg.Unique() {
		if !c.Active {
			continue
		}
		active++
		for _, token := range append([]string{c.BoardToken}, c.ExtraBoardTokens...) {
			want[c.ATS+"\t"+token]++
		}
	}
	if active == 0 {
		t.Fatal("the registry has no active company")
	}
	dir := t.TempDir()
	st, err := state.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	asked := map[string]int{}
	n := 0
	// No Registry option: the run takes the registry compiled into the binary.
	sum, err := Run(context.Background(), st, Options{
		Fetch: func(_ context.Context, ats, token string) ([]model.NormalizedJob, error) {
			mu.Lock()
			defer mu.Unlock()
			asked[ats+"\t"+token]++
			return nil, nil
		},
		Now:   time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC),
		NewID: func() string { n++; return fmt.Sprintf("%08x-0000-4000-8000-000000000000", n) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Companies != active || len(sum.Failures) != 0 {
		t.Errorf("%d companies fetched and %d failed, want %d and 0", sum.Companies, len(sum.Failures), active)
	}
	if !maps.Equal(asked, want) {
		t.Errorf("boards asked for differ from the registry's: %d keys, want %d", len(asked), len(want))
	}
	if err := state.Write(dir, st); err != nil {
		t.Fatal(err)
	}
	back, err := state.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(back.Runs) != active {
		t.Errorf("%d runs recorded, want %d", len(back.Runs), active)
	}
	bySlug := map[string]*state.Company{}
	for _, c := range back.Companies {
		bySlug[c.Slug] = c
	}
	if len(back.Companies) != len(reg.Unique()) || len(bySlug) != len(reg.Unique()) {
		t.Fatalf("%d company records (%d slugs) for %d registry companies", len(back.Companies), len(bySlug), len(reg.Unique()))
	}
	for _, c := range reg.Unique() {
		rec := bySlug[c.Slug]
		if rec == nil || rec.ATS != c.ATS || rec.BoardToken != c.BoardToken || rec.Active != c.Active {
			t.Errorf("%s: record %+v does not match the registry", c.Slug, rec)
		}
	}
}

func TestOnlySlugs(t *testing.T) {
	if OnlySlugs("  ") != nil {
		t.Error("blank means everyone")
	}
	got := OnlySlugs(" a , b,,c ")
	if len(got) != 3 || !got["a"] || !got["b"] || !got["c"] {
		t.Errorf("OnlySlugs = %v", got)
	}
}
