package web

import (
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/dnexdev/openintern/internal/board"
)

// Every versioned asset URL a page or the stylesheet names must exist and be
// cacheable for good, and a preloaded font must be the URL the stylesheet
// uses, or the browser downloads it twice.
func TestVersionedAssetsAreServedImmutable(t *testing.T) {
	limit := int64(100_000)
	handler := Handler(Options{
		Board: board.Options{
			DumpSource:   filepath.Join("testdata", "jobs.json"),
			HealthSource: filepath.Join("testdata", "missing-health.json"),
			Now:          func() time.Time { return parityNow },
		},
		Now:       func() time.Time { return parityNow },
		RateLimit: &limit,
	})
	page := request(t, handler, "/jobs")
	if page.Code != http.StatusOK {
		t.Fatalf("/jobs = %d", page.Code)
	}
	html := page.Body.String()
	inPage := regexp.MustCompile(`(?:href|src)="(/assets/[^"]+)"`).FindAllStringSubmatch(html, -1)
	sheet := regexp.MustCompile(`<link rel="stylesheet" href="([^"]+)"`).FindStringSubmatch(html)
	preload := regexp.MustCompile(`<link rel="preload" href="([^"]+)" as="font"`).FindStringSubmatch(html)
	if len(inPage) < 3 || sheet == nil || preload == nil {
		t.Fatalf("asset links in /jobs: %v", inPage)
	}
	urls := map[string]bool{}
	for _, m := range inPage {
		urls[m[1]] = true
	}
	base, err := url.Parse(sheet[1])
	if err != nil {
		t.Fatal(err)
	}
	css := request(t, handler, sheet[1]).Body.String()
	inSheet := map[string]bool{}
	for _, m := range regexp.MustCompile(`url\(\s*["']?([^"')\s]+)["']?\s*\)`).FindAllStringSubmatch(css, -1) {
		ref, err := url.Parse(m[1])
		if err != nil {
			t.Fatalf("url(%s): %v", m[1], err)
		}
		u := base.ResolveReference(ref).RequestURI()
		inSheet[u], urls[u] = true, true
	}
	if !inSheet[preload[1]] {
		t.Errorf("preloaded %s is not a URL the stylesheet uses: %v", preload[1], inSheet)
	}
	versioned := regexp.MustCompile(`^/assets/[^?]+\?v=[0-9a-f]{10}$`)
	for u := range urls {
		if !versioned.MatchString(u) {
			t.Errorf("%s has no content hash", u)
			continue
		}
		res := request(t, handler, u)
		if res.Code != http.StatusOK || res.Body.Len() == 0 {
			t.Errorf("%s = %d, %d bytes", u, res.Code, res.Body.Len())
		}
		if got := res.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
			t.Errorf("%s Cache-Control = %q", u, got)
		}
	}
}
