package ingest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/dnexdev/openintern/internal/fetch"
	"github.com/dnexdev/openintern/internal/model"
	"github.com/dnexdev/openintern/internal/registry"
	"github.com/dnexdev/openintern/internal/state"
)

func TestCompanyLogLine(t *testing.T) {
	got := CompanyLogLine("stripe", "greenhouse", 3, 1234567*time.Microsecond)
	if want := "[ingest] stripe ats=greenhouse requests=3 elapsed=1.235s\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	got = CompanyLogLine("tesla", "tesla", 0, 0)
	if want := "[ingest] tesla ats=tesla requests=0 elapsed=0.000s\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// boardStub answers every request and counts them per board host. A host
// starting with "down" answers 500.
type boardStub struct {
	mu   sync.Mutex
	seen map[string]int
}

func (b *boardStub) RoundTrip(req *http.Request) (*http.Response, error) {
	b.mu.Lock()
	b.seen[req.URL.Hostname()]++
	b.mu.Unlock()
	time.Sleep(time.Millisecond) // so a chunk's companies overlap
	status := 200
	if strings.HasPrefix(req.URL.Hostname(), "down") {
		status = 500
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
}

// logRegistry is a registry of n one-board companies (c00, c01, ...), "two"
// with two boards and "down" whose board answers 500.
func logRegistry(t *testing.T, n int) *registry.Registry {
	t.Helper()
	var y strings.Builder
	y.WriteString("companies:\n")
	add := func(slug, extra string) {
		fmt.Fprintf(&y, "  - name: %[1]s\n    slug: %[1]s\n    ats: greenhouse\n    board_token: %[1]s\n    careers_url: https://%[1]s.example\n%s", slug, extra)
	}
	for i := range n {
		add(fmt.Sprintf("c%02d", i), "")
	}
	add("two", "    extra_board_tokens:\n      - two-b\n")
	add("down", "")
	reg, err := registry.Load(fstest.MapFS{
		"companies/all.yaml":  {Data: []byte(y.String())},
		"curated/tier-1.yaml": {Data: []byte("slugs:\n  - two\n")},
		"apply-hosts.tsv":     {Data: []byte("company\thost\tpath_prefix\tadded\tnote\n")},
		"company-aliases.tsv": {Data: []byte("old_slug\tnew_slug\tdate\tnote\n")},
		"job-aliases.tsv":     {Data: []byte("old_job_id\tnew_job_id\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// pages is how many requests a board takes: c07 takes 8, two and two-b
// take 3 and 2, down takes 4 (each answered 500).
func pages(token string) int {
	switch token {
	case "two":
		return 3
	case "two-b":
		return 2
	case "down":
		return 4
	}
	var i int
	fmt.Sscanf(token, "c%d", &i)
	return i + 1
}

// A company's line carries the requests made for its own boards, whether it
// has one board, two, or a board that fails, and companies fetched at the
// same time do not count each other's. Run with -race.
func TestCompanyLogCountsRequestsPerCompany(t *testing.T) {
	const n = 2*Concurrency + 3 // several full chunks and a short one
	reg := logRegistry(t, n)
	stub := &boardStub{seen: map[string]int{}}
	fetcher := func(ctx context.Context, _, token string) ([]model.NormalizedJob, error) {
		var firstErr error
		for p := range pages(token) {
			// Attempts: 1, so the count is the pages asked for.
			_, err := fetch.JSONBody(ctx, fmt.Sprintf("https://%s.example/jobs?page=%d&token=secret", token, p), fetch.Options{Attempts: 1})
			if err != nil && firstErr == nil {
				firstErr = err
			}
		}
		return nil, firstErr
	}
	run := func(log io.Writer) (Summary, map[string][]byte) {
		t.Helper()
		st := state.New()
		sum, err := Run(fetch.WithRoundTripper(context.Background(), stub), st, Options{
			Fetch: fetcher, Registry: reg, CompanyLog: log,
			Now: time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC),
			NewID: func() func() string {
				id := 0
				return func() string { id++; return fmt.Sprintf("%08x-0000-4000-8000-000000000000", id) }
			}(),
		})
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := state.Write(dir, st); err != nil {
			t.Fatal(err)
		}
		files := map[string][]byte{"summary.json": sum.JSON()}
		for _, f := range []string{state.CompaniesFile, state.JobsFile, state.LastSeenFile, state.RunsFile} {
			if files[f], err = os.ReadFile(filepath.Join(dir, f)); err != nil {
				t.Fatal(err)
			}
		}
		return sum, files
	}

	var log bytes.Buffer
	sum, with := run(&log)
	_, without := run(nil)
	for f, b := range with {
		if !bytes.Equal(b, without[f]) {
			t.Errorf("%s differs when the company log is on", f)
		}
	}
	if len(sum.Failures) != 1 || sum.Failures[0].Slug != "down" {
		t.Fatalf("failures = %v, want only down", sum.Failures)
	}

	want := map[string]int{"two": 3 + 2, "down": 4}
	for i := range n {
		want[fmt.Sprintf("c%02d", i)] = i + 1
	}
	line := regexp.MustCompile(`^\[ingest\] (\S+) ats=greenhouse requests=(\d+) elapsed=\d+\.\d{3}s$`)
	got := map[string]int{}
	for _, l := range strings.Split(strings.TrimSuffix(log.String(), "\n"), "\n") {
		m := line.FindStringSubmatch(l)
		if m == nil {
			t.Fatalf("unexpected line %q", l)
		}
		if _, dup := got[m[1]]; dup {
			t.Errorf("%s logged twice", m[1])
		}
		var c int
		fmt.Sscan(m[2], &c)
		got[m[1]] = c
	}
	if len(got) != len(want) {
		t.Errorf("%d lines, want %d", len(got), len(want))
	}
	for slug, w := range want {
		if got[slug] != w {
			t.Errorf("%s: requests=%d, want %d", slug, got[slug], w)
		}
	}
	// The stub saw the same requests, twice over (two runs).
	if seen := stub.seen["two.example"] + stub.seen["two-b.example"]; seen != 2*want["two"] {
		t.Errorf("stub saw %d requests for two, want %d", seen, 2*want["two"])
	}
	if strings.Contains(log.String(), "http") || strings.Contains(log.String(), "secret") {
		t.Errorf("the log holds a URL:\n%s", log.String())
	}
}
