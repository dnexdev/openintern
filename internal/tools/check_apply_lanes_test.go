package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dnexdev/openintern/internal/applycheck"
)

func writeApplyDump(t *testing.T, urls []string) string {
	t.Helper()
	var jobs []map[string]any
	for i, u := range urls {
		jobs = append(jobs, map[string]any{"id": fmt.Sprint(i), "title": "Intern", "apply_url": u, "company": map[string]string{"slug": "acme"}})
	}
	b, err := json.Marshal(map[string]any{"jobs": jobs})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "jobs.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func stubProbe(t *testing.T, probe func(context.Context, string) applycheck.Result) {
	t.Helper()
	old := checkApplyProbe
	checkApplyProbe = probe
	t.Cleanup(func() { checkApplyProbe = old })
}

// 1083 links over 55 hosts, shaped like a real board (one host has 317).
func TestCheckApplyPacesEachSite(t *testing.T) {
	var urls []string
	add := func(host string, n int) {
		for i := range n {
			urls = append(urls, fmt.Sprintf("https://%s/jobs/%04d", host, i))
		}
	}
	add("big.example", 317)
	add("second.example.org", 131)
	add("job-boards.greenhouse.io", 92)
	add("boards.greenhouse.io", 55)
	add("a.wd5.myworkdayjobs.com", 44)
	add("b.wd1.myworkdayjobs.com", 37)
	for i := range 49 {
		add(fmt.Sprintf("careers.company%d.com", i), 8+i/33)
	}
	path := writeApplyDump(t, urls)
	const pace, latency = 500 * time.Millisecond, 400 * time.Millisecond

	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		busy, last, total, peak := map[string]bool{}, map[string]time.Time{}, 0, 0
		stubProbe(t, func(_ context.Context, u string) applycheck.Result {
			site := siteOf(u)
			mu.Lock()
			if busy[site] {
				t.Errorf("%s: two requests at once", site)
			}
			if end, ok := last[site]; ok && time.Since(end) < pace {
				t.Errorf("%s: requests %v apart, want at least %v", site, time.Since(end), pace)
			}
			busy[site] = true
			total++
			peak = max(peak, len(busy))
			mu.Unlock()
			time.Sleep(latency)
			mu.Lock()
			delete(busy, site)
			last[site] = time.Now()
			mu.Unlock()
			return applycheck.Result{Verdict: applycheck.Dead, Status: 404}
		})
		start := time.Now()
		var out, errOut strings.Builder
		code, err := checkApply(t.Context(), []string{path}, &out, &errOut, pace)
		took := time.Since(start)
		if err != nil || code != 1 {
			t.Fatalf("code=%d err=%v", code, err)
		}
		if total != len(urls) || peak > checkApplySites {
			t.Errorf("%d probes for %d links, %d sites at once", total, len(urls), peak)
		}
		one := time.Duration(len(urls))*(latency+pace) - pace
		t.Logf("%d links: %v, one queue would take %v", len(urls), took, one)
		if took > one/3 {
			t.Errorf("took %v, want under a third of %v", took, one)
		}
		// Output stays in URL order whatever order the probes finish in.
		var prev string
		for line := range strings.Lines(out.String()) {
			link := strings.Split(line, "\t")[4]
			if link <= prev {
				t.Fatalf("%s printed after %s", link, prev)
			}
			prev = link
		}
	})
}

func TestCheckApplyCancelled(t *testing.T) {
	path := writeApplyDump(t, []string{"https://a.example/jobs/1", "https://a.example/jobs/2", "https://b.example/jobs/1"})
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		stubProbe(t, func(context.Context, string) applycheck.Result {
			cancel()
			return applycheck.Result{Verdict: applycheck.Alive}
		})
		var out, errOut strings.Builder
		if code, err := checkApply(ctx, []string{path}, &out, &errOut, time.Hour); code != 1 || !errors.Is(err, context.Canceled) {
			t.Fatalf("code=%d err=%v, want 1 and context.Canceled", code, err)
		}
	})
}

func TestSiteOf(t *testing.T) {
	for u, want := range map[string]string{
		"https://Job-Boards.greenhouse.io/x/1":       "greenhouse.io",
		"https://acme.wd5.myworkdayjobs.com/en-US/1": "myworkdayjobs.com",
		"https://localhost/1":                        "localhost",
		"://bad":                                     "",
	} {
		if got := siteOf(u); got != want {
			t.Errorf("siteOf(%q) = %q, want %q", u, got, want)
		}
	}
}
