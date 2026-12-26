package site

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/dnexdev/openintern/internal/board"
)

// On a phone the filter panel is folded by a script inside the panel, which
// runs before the listings below it can be painted. Folding it later, from
// the deferred site.js, moves the whole list after the visitor has started
// reading. These checks fail if the fold goes back to the late place, or if
// the page stops working with JavaScript off.
func TestFiltersFoldBeforePaint(t *testing.T) {
	srv := newServer(t, "testdata/jobs.json", fixtureNow, board.Options{})
	for _, path := range []string{"/jobs", "/jobs?role=software"} {
		body := get(t, srv, path).body

		// JavaScript off: the panel is sent open, with the form inside it.
		panel := strings.Index(body, `<details class="filters" id="filters-panel" open>`)
		if panel < 0 {
			t.Fatalf("%s: the filter panel is not sent open", path)
		}
		const fold = `<script>if(window.matchMedia&&matchMedia("(max-width: 759px)").matches)document.getElementById("filters-panel").open=false</script>`
		if n := strings.Count(body, fold); n != 1 {
			t.Fatalf("%s: fold script found %d times, want 1", path, n)
		}
		at := strings.Index(body, fold)
		form := strings.Index(body, `id="filters"`)
		results := strings.Index(body, `id="results"`)
		if !(panel < at && at < form && form < results) {
			t.Errorf("%s: order is panel %d, fold script %d, form %d, results %d; the script must sit inside the panel, before the form and the results", path, panel, at, form, results)
		}

		// "Hide applied" needs site.js, so it is sent hidden. Its script keeps
		// its place in the row without showing it, and must directly follow it.
		const label = `<label class="choice hide-applied" hidden><input type="checkbox" data-hide-applied> Hide applied</label>`
		const hold = `<script>(function(l){l.hidden=false;l.style.visibility="hidden"})(document.currentScript.previousElementSibling)</script>`
		if n := strings.Count(body, label+hold); n != 1 {
			t.Errorf("%s: hidden \"Hide applied\" label followed by its script found %d times, want 1", path, n)
		}
		if strings.Index(body, label) < results {
			t.Errorf("%s: \"Hide applied\" is outside the results, so a filter change would not replace it", path)
		}
	}

	js, err := fs.ReadFile(Static(), "site.js")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(js), "filters-panel") {
		t.Error("site.js mentions filters-panel: the fold belongs to the inline script in jobs.html only")
	}
	// site.js is what makes "Hide applied" visible again.
	if !strings.Contains(string(js), `label.style.visibility = ""`) {
		t.Error("site.js no longer clears the visibility the inline script sets on \"Hide applied\"")
	}
}
