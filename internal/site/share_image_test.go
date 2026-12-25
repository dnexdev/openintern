package site

import (
	"image/png"
	"regexp"
	"strings"
	"testing"

	"github.com/dnexdev/openintern/internal/board"
)

// The share image tags must name the hashed asset, which is served with a
// year of caching, and not a path that reaches the function on every preview.
func TestShareImageTagsUseHashedAsset(t *testing.T) {
	srv := newServer(t, "testdata/jobs.json", fixtureNow, board.Options{})
	want := SiteURL + assetURL("og.png")
	if !regexp.MustCompile(`^https://openintern\.dev/assets/og\.png\?v=[0-9a-f]{10}$`).MatchString(want) {
		t.Fatalf("share image URL: %q", want)
	}
	for _, path := range []string{"/", "/jobs", "/docs", "/no-such-page"} {
		body := get(t, srv, path).body
		for _, tag := range []string{
			`<meta property="og:image" content="` + want + `">`,
			`<meta name="twitter:image" content="` + want + `">`,
		} {
			if !strings.Contains(body, tag) {
				t.Errorf("%s: missing %s", path, tag)
			}
		}
	}

	asset := get(t, srv, strings.TrimPrefix(want, SiteURL))
	if asset.status != 200 {
		t.Fatalf("hashed asset: %d", asset.status)
	}
	cfg, err := png.DecodeConfig(strings.NewReader(asset.body))
	if err != nil || cfg.Width != 1200 || cfg.Height != 630 {
		t.Fatalf("hashed asset: %v %dx%d", err, cfg.Width, cfg.Height)
	}
	// Cards already shared keep pointing at the old paths.
	for _, old := range []string{"/opengraph-image", "/twitter-image"} {
		r := get(t, srv, old)
		if r.status != 200 || r.body != asset.body {
			t.Errorf("%s: status %d, same image = %v", old, r.status, r.body == asset.body)
		}
	}
}
