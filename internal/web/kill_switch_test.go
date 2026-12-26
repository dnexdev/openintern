package web

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dnexdev/openintern/internal/board"
)

const (
	hiddenJobID   = "ecddac83-43da-4433-9cc9-ac1ad4b80153"
	hiddenJobPage = "/jobs/intuitive-surgical/robotics-and-controls-engineering-intern-ecddac83"
	hiddenTitle   = "Robotics and Controls Engineering Intern"
	otherJobID    = "4513e51d-69fe-4f66-b445-677a8cad4f49"
)

// everyRoute is what a visitor, a crawler or an API client can ask for.
var everyRoute = []string{
	"/", "/jobs", "/jobs?q=robotics", hiddenJobPage, "/jobs/" + hiddenJobID,
	"/health", "/docs", "/privacy", "/sitemap.xml", "/robots.txt",
	"/api/v1/jobs", "/api/v1/jobs?q=robotics&limit=100", "/api/v1/jobs/" + hiddenJobID,
	"/api/v1/companies", "/api/v1/health",
}

// siteHandler is the whole site and API over the test dump, with a clock the
// test moves and the given kill switch source ("" for none).
func siteHandler(t *testing.T, killSwitch string, maintenance *bool) (http.Handler, *time.Time) {
	t.Helper()
	t.Setenv("OPENINTERN_KILL_SWITCH_URL", "")
	t.Setenv("OPENINTERN_MAINTENANCE", "")
	now := parityNow
	clock := func() time.Time { return now }
	limit := int64(100_000)
	return Handler(Options{
		Board: board.Options{
			DumpSource:       filepath.Join("testdata", "jobs.json"),
			HealthSource:     filepath.Join("testdata", "missing-health.json"),
			KillSwitchSource: killSwitch,
			Now:              clock,
			// The fixture's jobs as recorded, whatever is delisted today.
			IsDelisted: func(string) bool { return false },
		},
		Now:         clock,
		RateLimit:   &limit,
		Maintenance: maintenance,
	}), &now
}

// A kill switch is configured and cannot be read on a new instance. Until it
// can, every route that could carry a listing answers 503, uncached, with a
// time to come back, and says nothing about any job. The uptime check reports
// the outage. Once the file can be read the site is back and the list holds.
func TestUnreadableKillSwitchWithholdsTheSite(t *testing.T) {
	for name, content := range map[string]*string{
		"missing file": nil,
		"a list":       ptr(`["` + hiddenJobID + `"]`),
		"misspelt key": ptr(`{"job":["` + hiddenJobID + `"]}`),
		"empty file":   ptr(``),
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "killswitch.json")
			if content != nil {
				if err := os.WriteFile(file, []byte(*content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			handler, now := siteHandler(t, file, nil)
			for _, route := range everyRoute {
				response := request(t, handler, route)
				if response.Code != http.StatusServiceUnavailable {
					t.Errorf("%s = %d, want 503 while the kill switch cannot be read", route, response.Code)
					continue
				}
				if got := response.Header().Get("Cache-Control"); got != "no-store" {
					t.Errorf("%s Cache-Control = %q", route, got)
				}
				if got := response.Header().Get("Retry-After"); got != "30" {
					t.Errorf("%s Retry-After = %q", route, got)
				}
				body := response.Body.String()
				for _, leak := range []string{hiddenJobID, hiddenJobID[:8], hiddenTitle, "intuitive", "Apply"} {
					if strings.Contains(body, leak) {
						t.Errorf("%s: the error answer contains %q", route, leak)
					}
				}
				wantType := "text/html; charset=utf-8"
				if strings.HasPrefix(route, "/api/") {
					wantType = "application/json"
				}
				if got := response.Header().Get("Content-Type"); got != wantType {
					t.Errorf("%s Content-Type = %q", route, got)
				}
			}
			api := request(t, handler, "/api/v1/jobs")
			if got := api.Body.String(); got != `{"error":"Unavailable","message":"OpenIntern can't load its listings right now. Please try again in a minute."}` {
				t.Errorf("API body = %s", got)
			}
			if page := request(t, handler, "/").Body.String(); !strings.Contains(page, "<h1>Temporarily unavailable</h1>") || !strings.Contains(page, `content="noindex"`) {
				t.Errorf("page body = %s", page)
			}

			status := request(t, handler, "/api/v1/status")
			if status.Code != http.StatusServiceUnavailable || status.Body.String() != `{"status":"down","error":"Kill switch unavailable"}` {
				t.Errorf("status = %d %s", status.Code, status.Body.String())
			}
			if got := status.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("status Cache-Control = %q", got)
			}
			// Files that carry no listing keep working.
			if favicon := request(t, handler, "/favicon.ico"); favicon.Code == http.StatusServiceUnavailable {
				t.Errorf("/favicon.ico = %d", favicon.Code)
			}

			// The file is put right; the site reads it at the next retry.
			if err := os.WriteFile(file, []byte(`{"jobs":["`+hiddenJobID+`"]}`), 0o600); err != nil {
				t.Fatal(err)
			}
			*now = now.Add(board.KillSwitchRetryInterval)
			for _, route := range []string{"/", "/jobs", "/sitemap.xml", "/api/v1/jobs", "/api/v1/companies", "/api/v1/jobs/" + otherJobID} {
				response := request(t, handler, route)
				if response.Code != http.StatusOK {
					t.Errorf("%s = %d once the kill switch loads", route, response.Code)
				}
				if strings.Contains(response.Body.String(), hiddenJobID[:8]) {
					t.Errorf("%s shows the hidden job", route)
				}
			}
			// The fixture dump is old, so the uptime check says "stale"; it no
			// longer blames the kill switch.
			if status := request(t, handler, "/api/v1/status"); !strings.Contains(status.Body.String(), `"status":"stale"`) {
				t.Errorf("status once the kill switch loads = %d %s", status.Code, status.Body.String())
			}
			if gone := request(t, handler, "/api/v1/jobs/"+hiddenJobID); gone.Code != http.StatusNotFound {
				t.Errorf("hidden job = %d, want 404", gone.Code)
			}
			if gone := request(t, handler, hiddenJobPage); gone.Code != http.StatusNotFound {
				t.Errorf("hidden job page = %d, want 404", gone.Code)
			}
		})
	}
}

func ptr(s string) *string { return &s }

// Production has no kill switch configured. Then the site must answer as if
// the kill switch code did not exist: every route 200 with its listings, the
// same on a cancelled request and a day later, and never the 503 above.
func TestWithoutAKillSwitchTheSiteStaysUp(t *testing.T) {
	for _, env := range []string{"", " "} {
		handler, now := siteHandler(t, "", nil)
		t.Setenv("OPENINTERN_KILL_SWITCH_URL", env)
		for _, step := range []time.Duration{0, board.KillSwitchRetryInterval, board.KillSwitchRefreshInterval, 24 * time.Hour} {
			*now = now.Add(step)
			for _, route := range everyRoute {
				response := request(t, handler, route)
				want := http.StatusOK
				if route == "/jobs/"+hiddenJobID {
					want = http.StatusTemporaryRedirect
				}
				if response.Code != want {
					t.Fatalf("env %q, %s later: %s = %d, want %d", env, step, route, response.Code, want)
				}
				if strings.Contains(response.Body.String(), "Temporarily unavailable") {
					t.Fatalf("env %q: %s shows the kill switch error page", env, route)
				}
			}
			for _, route := range []string{"/jobs?q=robotics", hiddenJobPage, "/sitemap.xml", "/api/v1/jobs/" + hiddenJobID} {
				if body := request(t, handler, route).Body.String(); !strings.Contains(body, hiddenJobID[:8]) {
					t.Fatalf("env %q: %s does not show the listing", env, route)
				}
			}
			if status := request(t, handler, "/api/v1/status"); status.Code == http.StatusServiceUnavailable && strings.Contains(status.Body.String(), "Kill switch") {
				t.Fatalf("env %q: status reports a kill switch outage: %s", env, status.Body.String())
			}
		}
	}
}

// Maintenance mode wins over an unreadable kill switch: the visitor is told
// about the maintenance, with its own retry time.
func TestMaintenanceWithUnreadableKillSwitch(t *testing.T) {
	on := true
	handler, _ := siteHandler(t, filepath.Join(t.TempDir(), "missing.json"), &on)
	page := request(t, handler, "/")
	if page.Code != http.StatusServiceUnavailable || !strings.Contains(page.Body.String(), "Down for maintenance") {
		t.Fatalf("page = %d %s", page.Code, page.Body.String())
	}
	if page.Header().Get("Retry-After") != "600" || page.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("headers = %#v", page.Header())
	}
	api := request(t, handler, "/api/v1/jobs")
	if api.Code != http.StatusServiceUnavailable || !strings.Contains(api.Body.String(), `"error":"Maintenance"`) {
		t.Fatalf("api = %d %s", api.Code, api.Body.String())
	}
}

// A maintenance flag in the last good list stays in force while the file
// cannot be read, like the rest of that list.
func TestMaintenanceFlagSurvivesFailedRefresh(t *testing.T) {
	file := filepath.Join(t.TempDir(), "killswitch.json")
	if err := os.WriteFile(file, []byte(`{"maintenance":true,"message":"Back at noon."}`), 0o600); err != nil {
		t.Fatal(err)
	}
	handler, now := siteHandler(t, file, nil)
	if page := request(t, handler, "/"); page.Code != http.StatusServiceUnavailable || !strings.Contains(page.Body.String(), "Back at noon.") {
		t.Fatalf("page = %d %s", page.Code, page.Body.String())
	}
	if err := os.WriteFile(file, []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(board.KillSwitchRefreshInterval)
	if page := request(t, handler, "/jobs"); page.Code != http.StatusServiceUnavailable || !strings.Contains(page.Body.String(), "Back at noon.") {
		t.Fatalf("after a failed refresh: page = %d %s", page.Code, page.Body.String())
	}
}
