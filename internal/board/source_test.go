package board

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dnexdev/openintern/internal/model"
)

const (
	testJobsBody      = `{"generatedAt":"2026-11-25T00:00:00.000Z","jobs":[{"id":"id","title":"Intern","company":{"name":"Example","slug":"example","ats":"lever"},"apply_url":"https://example.test/jobs/1","roles":["software"],"first_seen_at":"2026-11-25T00:00:00.000Z","last_seen_at":"2026-11-25T00:00:00.000Z"}]}`
	testCompaniesBody = `{"companies":[{"id":"1","name":"Example","slug":"example","ats":"lever","active":true}]}`
	testHealthBody    = `{"generatedAt":"2026-11-25T00:00:00.000Z","stats":{},"recent_ingest_runs":[]}`
)

func writeTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func fileStore(t *testing.T, now *time.Time) (*Store, string) {
	directory := t.TempDir()
	writeTestFile(t, filepath.Join(directory, "jobs.json"), testJobsBody)
	store := NewStore(Options{
		DumpSource: filepath.Join(directory, "jobs.json"),
		Now:        func() time.Time { return *now },
		IsPublic:   func(model.DumpJob, time.Time) bool { return true },
	})
	return store, directory
}

func TestJobsDumpPointerChangesOnlyWithTheDump(t *testing.T) {
	now := time.Date(2026, time.November, 25, 1, 0, 0, 0, time.UTC)
	store, directory := fileStore(t, &now)
	ctx := context.Background()
	first, err := store.jobsDump(ctx)
	if err != nil || first.Count != 1 {
		t.Fatalf("first = %+v, %v", first, err)
	}
	now = now.Add(DumpRefreshInterval / 2)
	if again, _ := store.jobsDump(ctx); again != first {
		t.Fatal("unchanged dump returned a different pointer")
	}

	writeTestFile(t, filepath.Join(directory, "jobs.json"), `{"jobs":`)
	now = now.Add(DumpRefreshInterval)
	if kept, err := store.jobsDump(ctx); err != nil || kept != first {
		t.Fatalf("failed reload = %p, %v; want the first copy %p", kept, err, first)
	}

	writeTestFile(t, filepath.Join(directory, "jobs.json"), testJobsBody)
	now = now.Add(DumpRefreshInterval)
	if reloaded, err := store.jobsDump(ctx); err != nil || reloaded == first {
		t.Fatalf("reload = %p, %v; want a new copy", reloaded, err)
	}
}

func TestCompaniesDumpAvailability(t *testing.T) {
	now := time.Date(2026, time.November, 25, 1, 0, 0, 0, time.UTC)
	store, directory := fileStore(t, &now)
	ctx := context.Background()
	path := filepath.Join(directory, "companies.json")

	if companies, available := store.companiesDump(ctx); available || companies != nil {
		t.Fatalf("no file: %v, %v", companies, available)
	}
	// An older release without the file is asked once an interval, not on every request.
	writeTestFile(t, path, testCompaniesBody)
	now = now.Add(DumpRefreshInterval - time.Second)
	if _, available := store.companiesDump(ctx); available {
		t.Fatal("asked again inside the interval")
	}
	now = now.Add(time.Second)
	companies, available := store.companiesDump(ctx)
	if !available || len(companies) != 1 || companies[0].Slug != "example" {
		t.Fatalf("file present: %v, %v", companies, available)
	}

	for _, broken := range []string{`{"companies":`, `{}`} {
		writeTestFile(t, path, broken)
		now = now.Add(DumpRefreshInterval)
		companies, available = store.companiesDump(ctx)
		if !available || len(companies) != 1 {
			t.Fatalf("broken file %q: %v, %v; want the last good copy", broken, companies, available)
		}
	}
}

func TestHealthSnapshotValidity(t *testing.T) {
	now := time.Date(2026, time.November, 25, 1, 0, 0, 0, time.UTC)
	store, directory := fileStore(t, &now)
	ctx := context.Background()
	path := filepath.Join(directory, "health.json")

	for _, invalid := range []string{`{`, `{"recent_ingest_runs":[]}`, `{"stats":null,"recent_ingest_runs":[]}`, `{"stats":{}}`} {
		writeTestFile(t, path, invalid)
		if snapshot, err := store.HealthSnapshot(ctx); err == nil {
			t.Fatalf("%s: accepted as %+v", invalid, snapshot)
		}
		now = now.Add(retryWithoutCopyMax)
	}
	writeTestFile(t, path, testHealthBody)
	first, err := store.HealthSnapshot(ctx)
	if err != nil || first == nil {
		t.Fatalf("valid snapshot: %v", err)
	}
	writeTestFile(t, path, `{"stats":{}}`)
	now = now.Add(DumpRefreshInterval)
	if kept, err := store.HealthSnapshot(ctx); err != nil || kept != first {
		t.Fatalf("invalid reload = %p, %v; want the last good copy", kept, err)
	}
}

// A file host that accepts and never answers, with no copy yet: requests
// that arrive together share one attempt, and the home page's later calls
// in the same request are answered from the remembered failure.
func TestHangingHostCostsOneAttempt(t *testing.T) {
	var hits atomic.Int32
	release := make(chan struct{})
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer host.Close()
	defer close(release)

	store := NewStore(Options{
		DumpSource: host.URL + "/jobs.json",
		HTTPClient: &http.Client{Timeout: 200 * time.Millisecond},
	})
	started := time.Now()
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if _, err := store.DumpStatus(context.Background()); err == nil {
				t.Error("hanging host: no error")
			}
		})
	}
	wg.Wait()
	for range 3 {
		if _, err := store.DumpStatus(context.Background()); err == nil {
			t.Fatal("remembered failure: no error")
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("%d attempts, want 1", got)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("took %v, want about one timeout", elapsed)
	}
}

// Reloads behind a request are off unless OPENINTERN_RELOAD_AHEAD=on. By
// default the hour ends as it always has: nothing is fetched in its last
// minutes, and the first request after it waits for the load.
func TestReloadAheadIsOptIn(t *testing.T) {
	for _, c := range []struct {
		setting    string
		wantBehind int32
	}{{"", 0}, {"off", 0}, {"1", 0}, {"on", 1}} {
		t.Setenv("OPENINTERN_RELOAD_AHEAD", c.setting)
		var hits atomic.Int32
		host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hits.Add(1)
			fmt.Fprintf(w, `{"generatedAt":"load %d","jobs":[]}`, n)
		}))
		now := time.Date(2026, time.November, 25, 1, 0, 0, 0, time.UTC)
		store := NewStore(Options{DumpSource: host.URL + "/jobs.json", Now: func() time.Time { return now }})
		generated := func() string {
			dump, err := store.jobsDump(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			return dump.GeneratedAt
		}
		if got := generated(); got != "load 1" {
			t.Fatalf("first = %q", got)
		}
		now = now.Add(DumpRefreshInterval - time.Minute)
		if got := generated(); got != "load 1" {
			t.Fatalf("OPENINTERN_RELOAD_AHEAD=%q, last minute of the hour: %q, want the copy in hand", c.setting, got)
		}
		deadline := time.Now().Add(2 * time.Second)
		for hits.Load() < 1+c.wantBehind && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		if got := hits.Load() - 1; got != c.wantBehind {
			t.Errorf("OPENINTERN_RELOAD_AHEAD=%q: %d reloads behind the request, want %d", c.setting, got, c.wantBehind)
		}
		if c.wantBehind == 0 {
			now = now.Add(time.Minute)
			if got := generated(); got != "load 2" || hits.Load() != 2 {
				t.Errorf("OPENINTERN_RELOAD_AHEAD=%q, first request after the hour: %q after %d loads, want it to wait for load 2", c.setting, got, hits.Load())
			}
		}
		host.Close()
	}
}

// A dump swapped in by a reload that ran behind a request reaches the shared
// public job set: the listing it dropped is gone on the next request.
func TestReloadBehindRequestReplacesPublicSet(t *testing.T) {
	t.Setenv("OPENINTERN_RELOAD_AHEAD", "on")
	now := time.Date(2026, time.November, 25, 1, 0, 0, 0, time.UTC)
	store, directory := fileStore(t, &now)
	ctx := context.Background()
	if status, err := store.DumpStatus(ctx); err != nil || status.ActiveJobs != 1 {
		t.Fatalf("first = %+v, %v", status, err)
	}

	writeTestFile(t, filepath.Join(directory, "jobs.json"), `{"generatedAt":"2026-11-25T00:55:00.000Z","jobs":[]}`)
	now = now.Add(DumpRefreshInterval - time.Minute)
	if status, err := store.DumpStatus(ctx); err != nil || status.ActiveJobs != 1 {
		t.Fatalf("in the margin = %+v, %v; want the copy in hand", status, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, err := store.DumpStatus(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if status.ActiveJobs == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the removed listing is still public after the reload")
		}
		time.Sleep(time.Millisecond)
	}
}
