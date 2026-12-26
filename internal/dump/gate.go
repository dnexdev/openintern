package dump

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/dnexdev/openintern/internal/registry"
	"github.com/dnexdev/openintern/internal/state/jsjson"
)

// GateOptions configures Gate.
type GateOptions struct {
	// Table is the apply-host allowlist built into this binary; nil uses
	// the embedded registry's.
	Table registry.Table
	// Enforce makes off-allowlist apply URLs a problem (OPENINTERN_APPLY_HOSTS
	// =enforce); otherwise they are counted and warned about.
	Enforce bool
	// Approved reports whether data/expected-delta.json approves a scope
	// ("total", "ats:<name>") today.
	Approved func(scope string) bool
	// Delisted is the delist list of the checkout this gate was built from;
	// nil uses the one compiled into this binary. It is never taken from the
	// dump under test: a dump cannot vouch for itself.
	Delisted []registry.Delisted
}

// GateResult is what the dump gate found.
type GateResult struct {
	Problems []string // integrity, allowlist and denylist failures
	Holds    []string // circuit-breaker swings against the previous release
	OffList  int      // off-allowlist apply URLs (warned about in warn mode)
	Enforce  bool
	Jobs     int
}

// Gate is the publish gate for the daily dump. It holds the release when
// MANIFEST.json is empty, does not list every file in the directory, lists a
// file that is not there or does not match one; when an apply URL is not
// https or not on the allowlist (enforce mode); when a job on this
// checkout's delist list is in any file, or denylist.json does not name
// exactly that list; or when, against the previous release (prevDir,
// optional), the job total moves more than 10%, an ATS drops more than 15%
// and more than 10 jobs, or an ATS with at least 5 jobs drops to zero,
// unless approved. Unreadable or malformed files are errors.
func Gate(newDir, prevDir string, opts GateOptions) (GateResult, error) {
	res := GateResult{Enforce: opts.Enforce}
	table := opts.Table
	if table == nil {
		table = registry.Default().ApplyHosts()
	}
	approved := opts.Approved
	if approved == nil {
		approved = func(string) bool { return false }
	}

	// 1. Integrity: MANIFEST.json names every file that would be published,
	// and each one matches it. Everything in the directory is uploaded, so a
	// file the manifest leaves out would ship unchecked.
	manifest, err := readJSON(filepath.Join(newDir, "MANIFEST.json"))
	if err != nil {
		return res, err
	}
	entries, err := os.ReadDir(newDir)
	if err != nil {
		return res, err
	}
	present := map[string]bool{}
	for _, e := range entries {
		present[e.Name()] = e.Type().IsRegular()
	}
	files, _ := get(manifest, "files").(jsjson.Object)
	if len(files) == 0 {
		res.Problems = append(res.Problems, "MANIFEST.json lists no files")
	}
	listed := map[string]bool{}
	contents := map[string][]byte{}
	for _, m := range files {
		listed[m.Key] = true
		if !present[m.Key] {
			res.Problems = append(res.Problems, m.Key+": listed in MANIFEST.json and not a file of the dump")
			continue
		}
		buf, err := os.ReadFile(filepath.Join(newDir, m.Key))
		if err != nil {
			return res, err
		}
		contents[m.Key] = buf
		sum := sha256.Sum256(buf)
		entry, _ := m.Value.(jsjson.Object)
		want, _ := get(entry, "sha256").(string)
		size, _ := get(entry, "bytes").(float64)
		if hex.EncodeToString(sum[:]) != want || float64(len(buf)) != size {
			res.Problems = append(res.Problems, m.Key+": does not match MANIFEST.json")
		}
	}
	for _, e := range entries {
		if name := e.Name(); name != "MANIFEST.json" && !listed[name] {
			res.Problems = append(res.Problems, name+": not listed in MANIFEST.json")
		}
	}

	// 2. Delistings, from the list this gate was built with. denylist.json
	// must tell mirrors exactly that list, and none of its jobs may be in
	// any file.
	delisted := opts.Delisted
	if delisted == nil {
		delisted = registry.DelistedJobs()
	}
	deny := map[string]bool{}
	for _, d := range delisted {
		deny[strings.ToLower(strings.TrimSpace(d.ID))] = true
	}
	denyFile, err := readJSON(filepath.Join(newDir, "denylist.json"))
	if err != nil {
		return res, err
	}
	named := map[string]bool{}
	for _, j := range list(get(denyFile, "jobs")) {
		id := strings.ToLower(str(get(j, "id")))
		named[id] = true
		if !deny[id] {
			res.Problems = append(res.Problems, "denylist.json names "+id+", which this checkout does not delist")
		}
	}
	for _, d := range delisted {
		if id := strings.ToLower(strings.TrimSpace(d.ID)); !named[id] {
			res.Problems = append(res.Problems, "denylist.json does not name delisted job "+id)
		}
	}
	for _, m := range files {
		// jobs.json is checked job by job below.
		if m.Key == "jobs.json" || m.Key == "denylist.json" || contents[m.Key] == nil {
			continue
		}
		text := contents[m.Key]
		if strings.HasSuffix(m.Key, ".gz") {
			if zr, err := gzip.NewReader(bytes.NewReader(text)); err == nil {
				text, _ = io.ReadAll(zr)
			}
		}
		text = bytes.ToLower(text)
		for _, d := range delisted {
			if id := strings.ToLower(strings.TrimSpace(d.ID)); id != "" && bytes.Contains(text, []byte(id)) {
				res.Problems = append(res.Problems, "delisted job "+id+" is in "+m.Key)
			}
		}
	}

	// 3. Every apply link is https and on the allowlist built into this binary.
	dump, err := readJSON(filepath.Join(newDir, "jobs.json"))
	if err != nil {
		return res, err
	}
	jobs := list(get(dump, "jobs"))
	res.Jobs = len(jobs)
	for _, j := range jobs {
		id := str(get(j, "id"))
		if deny[strings.ToLower(id)] {
			res.Problems = append(res.Problems, "delisted job "+id+" is in the dump")
		}
		slug, url := str(get(get(j, "company"), "slug")), str(get(j, "apply_url"))
		if !registry.CheckApplyURL(slug, url, table).OK {
			res.OffList++
			if opts.Enforce {
				res.Problems = append(res.Problems, "off-allowlist apply URL for "+slug+": "+url)
			}
		}
	}

	// 4. Circuit breaker against the previous release.
	if prevDir == "" {
		return res, nil
	}
	if _, err := os.Stat(filepath.Join(prevDir, "jobs.json")); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return res, nil
		}
		return res, err
	}
	prev, err := readJSON(filepath.Join(prevDir, "jobs.json"))
	if err != nil {
		return res, err
	}
	prevJobs := list(get(prev, "jobs"))
	beforeOrder, before := countATS(prevJobs)
	_, after := countATS(jobs)
	prevTotal, newTotal := len(prevJobs), len(jobs)
	if prevTotal > 0 && math.Abs(float64(newTotal-prevTotal))/float64(prevTotal) > 0.1 && !approved("total") {
		res.Holds = append(res.Holds, fmt.Sprintf("total %d → %d (more than 10%%)", prevTotal, newTotal))
	}
	for _, ats := range beforeOrder {
		b, a := before[ats], after[ats]
		drop := b - a
		if a == 0 && b >= 5 && !approved("ats:"+ats) {
			res.Holds = append(res.Holds, fmt.Sprintf("%s %d → 0", ats, b))
		} else if drop > 10 && float64(drop)/float64(b) > 0.15 && !approved("ats:"+ats) {
			res.Holds = append(res.Holds, fmt.Sprintf("%s %d → %d", ats, b, a))
		}
	}
	return res, nil
}

// Report renders the result as the script printed it: what goes to stdout,
// what goes to stderr, and the exit code (0 publish, 1 hold).
func (r GateResult) Report() (stdout, stderr string, code int) {
	var out, errb strings.Builder
	if r.OffList > 0 && !r.Enforce {
		errb.WriteString("dump-gate: " + strconv.Itoa(r.OffList) + " apply URLs off the allowlist (warn mode)\n")
	}
	if len(r.Problems) > 0 || len(r.Holds) > 0 {
		for _, p := range r.Problems {
			errb.WriteString("dump-gate: " + p + "\n")
		}
		for _, h := range r.Holds {
			errb.WriteString("dump-gate: hold: " + h + "\n")
		}
		errb.WriteString("dump-gate: not publishing. Approve an expected change in data/expected-delta.json if it is real.\n")
		return out.String(), errb.String(), 1
	}
	out.WriteString("dump-gate: ok (" + strconv.Itoa(r.Jobs) + " jobs)\n")
	return out.String(), errb.String(), 0
}

func readJSON(path string) (any, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	v, err := jsjson.Parse(jsjson.DecodeUTF8(b))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return v, nil
}

func get(v any, key string) any {
	o, _ := v.(jsjson.Object)
	x, ok := o.Get(key)
	if !ok {
		return nil
	}
	return x
}

func list(v any) []any {
	l, _ := v.([]any)
	return l
}

// str is a JSON value as the script's string operations saw it.
func str(v any) string {
	if v == nil {
		return "undefined"
	}
	return jsString(v)
}

// countATS counts jobs by company.ats, keys in first-seen order.
func countATS(jobs []any) ([]string, map[string]int) {
	var order []string
	by := map[string]int{}
	for _, j := range jobs {
		ats := str(get(get(j, "company"), "ats"))
		if _, ok := by[ats]; !ok {
			order = append(order, ats)
		}
		by[ats]++
	}
	return order, by
}
