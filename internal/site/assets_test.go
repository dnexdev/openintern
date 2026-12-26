package site

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/dnexdev/openintern/internal/board"
)

var (
	linkTag  = regexp.MustCompile(`<link rel="(preload|stylesheet)" href="([^"]+)"`)
	cssRef   = regexp.MustCompile(`url\(\s*["']?([^"')\s]+)["']?\s*\)`)
	versionQ = regexp.MustCompile(`\?v=[0-9a-f]{10}$`)
)

// A font the layout preloads is only used by the browser when the stylesheet
// asks for exactly the same URL; any difference means a second download.
func TestStylesheetAssetURLsMatchTheLayout(t *testing.T) {
	srv := newServer(t, "testdata/jobs.json", fixtureNow, board.Options{})
	page := get(t, srv, "/")
	var sheet string
	var preloads []string
	for _, m := range linkTag.FindAllStringSubmatch(page.body, -1) {
		if m[1] == "stylesheet" {
			sheet = m[2]
		} else {
			preloads = append(preloads, m[2])
		}
	}
	if sheet != assetURL("site.css") || len(preloads) == 0 {
		t.Fatalf("layout links: stylesheet %q, preloads %q", sheet, preloads)
	}

	css := get(t, srv, sheet)
	if css.status != 200 || !strings.HasPrefix(css.header.Get("Content-Type"), "text/css") {
		t.Fatalf("%s: %d %s", sheet, css.status, css.header.Get("Content-Type"))
	}
	sum := sha256.Sum256([]byte(css.body))
	if want := "?v=" + hex.EncodeToString(sum[:5]); !strings.HasSuffix(sheet, want) {
		t.Errorf("stylesheet URL %s does not carry the hash of the bytes served (%s)", sheet, want)
	}

	base, err := url.Parse(sheet)
	if err != nil {
		t.Fatal(err)
	}
	inSheet := map[string]bool{}
	for _, m := range cssRef.FindAllStringSubmatch(css.body, -1) {
		ref, err := url.Parse(m[1])
		if err != nil {
			t.Fatalf("url(%s): %v", m[1], err)
		}
		u := base.ResolveReference(ref)
		if u.Host != "" || !strings.HasPrefix(u.Path, AssetPrefix) {
			continue
		}
		got := u.RequestURI()
		inSheet[got] = true
		if want := assetURL(strings.TrimPrefix(u.Path, AssetPrefix)); got != want || !versionQ.MatchString(got) {
			t.Errorf("stylesheet asks for %s, the asset function gives %s", got, want)
		}
		if r := get(t, srv, got); r.status != 200 {
			t.Errorf("%s: %d", got, r.status)
		}
	}
	if len(inSheet) < 2 {
		t.Errorf("found %d asset URLs in the stylesheet, want both fonts", len(inSheet))
	}
	for _, p := range preloads {
		if !inSheet[p] {
			t.Errorf("preloaded %s is not a URL the stylesheet uses: %v", p, inSheet)
		}
	}
}

func TestAssetSetVersionsStylesheetReferences(t *testing.T) {
	build := func(font string) (*assetSet, string) {
		t.Helper()
		set, err := newAssetSet(fstest.MapFS{
			"a.css":           {Data: []byte(`@font-face{src:url("fonts/f.woff2") format("woff2")} i{background:url(  'img/x.svg' )} b{background:url(img/x.svg)} u{background:url("data:image/png;base64,AA")} s{background:url(/logos/x.png)} q{background:url("https://example.com/y.png")} p{background:url(missing.png)} v{background:url(img/x.svg?v=old)}`)},
			"themes/dark.css": {Data: []byte(`a{background:url("../img/x.svg")}`)},
			"fonts/f.woff2":   {Data: []byte(font)},
			"img/x.svg":       {Data: []byte("<svg/>")},
		})
		if err != nil {
			t.Fatal(err)
		}
		css, err := fs.ReadFile(set.files, "a.css")
		if err != nil {
			t.Fatal(err)
		}
		return set, string(css)
	}
	set, css := build("one")
	f, x := set.hashes["fonts/f.woff2"], set.hashes["img/x.svg"]
	want := `@font-face{src:url("fonts/f.woff2?v=` + f + `") format("woff2")} i{background:url(  'img/x.svg?v=` + x + `' )} b{background:url(img/x.svg?v=` + x + `)} u{background:url("data:image/png;base64,AA")} s{background:url(/logos/x.png)} q{background:url("https://example.com/y.png")} p{background:url(missing.png)} v{background:url(img/x.svg?v=old)}`
	if css != want {
		t.Errorf("rewritten stylesheet:\n got %s\nwant %s", css, want)
	}
	if dark, _ := fs.ReadFile(set.files, "themes/dark.css"); string(dark) != `a{background:url("../img/x.svg?v=`+x+`")}` {
		t.Errorf("nested stylesheet: %s", dark)
	}
	if got := set.url("a.css"); got != AssetPrefix+"a.css?v="+contentHash([]byte(css)) {
		t.Errorf("stylesheet URL %s is not the hash of the rewritten bytes", got)
	}
	if info, err := fs.Stat(set.files, "a.css"); err != nil || info.Size() != int64(len(css)) || info.IsDir() {
		t.Errorf("stat a.css: %v %v", info, err)
	}
	if raw, _ := fs.ReadFile(set.files, "img/x.svg"); string(raw) != "<svg/>" {
		t.Errorf("other files must be served as they are: %q", raw)
	}

	// A new font must change the font URL and, through it, the stylesheet URL.
	changed, css2 := build("two")
	if changed.hashes["fonts/f.woff2"] == f || css2 == css || changed.url("a.css") == set.url("a.css") {
		t.Errorf("a changed font left URLs as they were: %s %s", changed.url("fonts/f.woff2"), changed.url("a.css"))
	}
	if changed.url("nope.css") != AssetPrefix+"nope.css" {
		t.Errorf("unknown asset: %s", changed.url("nope.css"))
	}
}
