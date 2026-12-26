package dump

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dnexdev/openintern/internal/registry"
)

// testdata/gate holds dump directories and what the gate printed for each
// (results.json): exit code, stdout and stderr. The approvals of the
// recorded day are in testdata/gate/expected-delta.json, so tidying the
// live data/expected-delta.json does not change the outcome here.
func TestGateMatchesScript(t *testing.T) {
	b, err := os.ReadFile("testdata/gate/results.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Today   string
		Results []struct {
			Name           string
			Prev           bool
			Env            map[string]string
			Code           int
			Stdout, Stderr string
		}
	}
	if err := json.Unmarshal(b, &golden); err != nil {
		t.Fatal(err)
	}
	expected, err := registry.LoadExpectedDelta(os.DirFS("testdata/gate"))
	if err != nil {
		t.Fatal(err)
	}
	if len(expected.Approvals) == 0 {
		t.Fatal("testdata/gate/expected-delta.json has no approvals")
	}
	for _, c := range golden.Results {
		t.Run(c.Name, func(t *testing.T) {
			dir := filepath.Join("testdata/gate", c.Name)
			prev := ""
			if c.Prev {
				prev = filepath.Join(dir, "prev")
			}
			res, err := Gate(filepath.Join(dir, "new"), prev, GateOptions{
				// Same trim semantics as ApplyHostModeFromEnv / dump-gate CLI.
				Enforce:  strings.TrimSpace(c.Env["OPENINTERN_APPLY_HOSTS"]) == "enforce",
				Approved: func(scope string) bool { return expected.Approved(scope, golden.Today) },
				Delisted: gateDelisted,
			})
			if err != nil {
				t.Fatal(err)
			}
			stdout, stderr, code := res.Report()
			if code != c.Code || stdout != c.Stdout || stderr != c.Stderr {
				t.Errorf("got %d %q %q\nwant %d %q %q", code, stdout, stderr, c.Code, c.Stdout, c.Stderr)
			}
		})
	}
}

// gateDelisted is the delist list the gate fixtures were recorded with. The
// tests give it to the gate, so a takedown added to the live list changes
// nothing here.
var gateDelisted = []registry.Delisted{{ID: "cbb76a8d-0726-4a2a-b84d-8f359be23a90", Reason: "r"}}

const (
	gateJob      = `{"id":"%s","company":{"slug":"stripe","ats":"greenhouse"},"apply_url":"https://stripe.com/jobs/listing/1"}`
	gateDenylist = `{"generatedAt":"x","jobs":[{"id":"cbb76a8d-0726-4a2a-b84d-8f359be23a90","reason":"r"}]}`
	gateOtherID  = "11111111-2222-4333-8444-555555555555"
)

// gateDump writes a dump directory: the given files and a MANIFEST.json that
// lists them all correctly, unless files holds a MANIFEST.json of its own.
func gateDump(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	manifest := map[string]any{}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(body))
		manifest[name] = map[string]any{"sha256": hex.EncodeToString(sum[:]), "bytes": len(body)}
	}
	if _, own := files["MANIFEST.json"]; !own {
		b, err := json.Marshal(map[string]any{"files": manifest})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "MANIFEST.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func gateProblems(t *testing.T, dir string) []string {
	t.Helper()
	res, err := Gate(dir, "", GateOptions{Delisted: gateDelisted})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, code := res.Report(); (code != 0) != (len(res.Problems) > 0) {
		t.Fatalf("exit code %d with problems %v", code, res.Problems)
	}
	return res.Problems
}

func jobsFile(ids ...string) string {
	jobs := make([]string, len(ids))
	for i, id := range ids {
		jobs[i] = fmt.Sprintf(gateJob, id)
	}
	return `{"jobs":[` + strings.Join(jobs, ",") + `]}`
}

// The delist list is the gate's own. A dump that carries a delisted job and
// a denylist.json that no longer names it is held: the dump does not get to
// say what is delisted.
func TestGateUsesItsOwnDelistList(t *testing.T) {
	good := map[string]string{"jobs.json": jobsFile(gateOtherID), "denylist.json": gateDenylist}
	if problems := gateProblems(t, gateDump(t, good)); len(problems) != 0 {
		t.Fatalf("an honest dump is held: %v", problems)
	}
	for name, c := range map[string]struct {
		files map[string]string
		want  []string
	}{
		"job present, denylist emptied": {
			map[string]string{"jobs.json": jobsFile("CBB76A8D-0726-4A2A-B84D-8F359BE23A90"), "denylist.json": `{"generatedAt":"x","jobs":[]}`},
			[]string{"denylist.json does not name delisted job cbb76a8d-0726-4a2a-b84d-8f359be23a90", "delisted job CBB76A8D-0726-4A2A-B84D-8F359BE23A90 is in the dump"},
		},
		"job present, denylist an empty object": {
			map[string]string{"jobs.json": jobsFile("cbb76a8d-0726-4a2a-b84d-8f359be23a90"), "denylist.json": `{}`},
			[]string{"denylist.json does not name delisted job cbb76a8d-0726-4a2a-b84d-8f359be23a90", "delisted job cbb76a8d-0726-4a2a-b84d-8f359be23a90 is in the dump"},
		},
		"job absent, denylist emptied": {
			map[string]string{"jobs.json": jobsFile(gateOtherID), "denylist.json": `{"generatedAt":"x","jobs":[]}`},
			[]string{"denylist.json does not name delisted job cbb76a8d-0726-4a2a-b84d-8f359be23a90"},
		},
		"denylist names a job this checkout does not delist": {
			map[string]string{"jobs.json": jobsFile(), "denylist.json": `{"jobs":[{"id":"cbb76a8d-0726-4a2a-b84d-8f359be23a90"},{"id":"` + gateOtherID + `"}]}`},
			[]string{"denylist.json names " + gateOtherID + ", which this checkout does not delist"},
		},
		"job only in the CSV": {
			map[string]string{"jobs.json": jobsFile(gateOtherID), "denylist.json": gateDenylist, "jobs.csv": "id,title\nCBB76A8D-0726-4A2A-B84D-8F359BE23A90,Intern\n"},
			[]string{"delisted job cbb76a8d-0726-4a2a-b84d-8f359be23a90 is in jobs.csv"},
		},
		"job only in the compressed copy": {
			map[string]string{"jobs.json": jobsFile(gateOtherID), "denylist.json": gateDenylist, "jobs.json.gz": string(Gzip([]byte(jobsFile("cbb76a8d-0726-4a2a-b84d-8f359be23a90"))))},
			[]string{"delisted job cbb76a8d-0726-4a2a-b84d-8f359be23a90 is in jobs.json.gz"},
		},
	} {
		if got := gateProblems(t, gateDump(t, c.files)); !slices.Equal(got, c.want) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, c.want)
		}
	}
}

// Every file in the directory is published, so MANIFEST.json has to name
// every one of them, and nothing else.
func TestGateRefusesIncompleteManifest(t *testing.T) {
	jobs, deny := jobsFile(gateOtherID), gateDenylist
	sum := func(body string) string {
		h := sha256.Sum256([]byte(body))
		return fmt.Sprintf(`{"sha256":"%s","bytes":%d}`, hex.EncodeToString(h[:]), len(body))
	}
	for name, c := range map[string]struct {
		files map[string]string
		want  []string
	}{
		"empty object": {
			map[string]string{"jobs.json": jobs, "denylist.json": deny, "MANIFEST.json": `{}`},
			[]string{"MANIFEST.json lists no files", "denylist.json: not listed in MANIFEST.json", "jobs.json: not listed in MANIFEST.json"},
		},
		"no files": {
			map[string]string{"jobs.json": jobs, "denylist.json": deny, "MANIFEST.json": `{"files":{}}`},
			[]string{"MANIFEST.json lists no files", "denylist.json: not listed in MANIFEST.json", "jobs.json: not listed in MANIFEST.json"},
		},
		"files is a list": {
			map[string]string{"jobs.json": jobs, "denylist.json": deny, "MANIFEST.json": `{"files":["jobs.json","denylist.json"]}`},
			[]string{"MANIFEST.json lists no files", "denylist.json: not listed in MANIFEST.json", "jobs.json: not listed in MANIFEST.json"},
		},
		"one file left out": {
			map[string]string{"jobs.json": jobs, "denylist.json": deny, "extra.html": "<p>not ours</p>",
				"MANIFEST.json": `{"files":{"jobs.json":` + sum(jobs) + `,"denylist.json":` + sum(deny) + `}}`},
			[]string{"extra.html: not listed in MANIFEST.json"},
		},
		"jobs.json left out": {
			map[string]string{"jobs.json": jobs, "denylist.json": deny, "MANIFEST.json": `{"files":{"denylist.json":` + sum(deny) + `}}`},
			[]string{"jobs.json: not listed in MANIFEST.json"},
		},
		"a listed file is missing": {
			map[string]string{"jobs.json": jobs, "denylist.json": deny,
				"MANIFEST.json": `{"files":{"jobs.json":` + sum(jobs) + `,"denylist.json":` + sum(deny) + `,"jobs.csv":` + sum("") + `}}`},
			[]string{"jobs.csv: listed in MANIFEST.json and not a file of the dump"},
		},
		"a file outside the dump": {
			map[string]string{"jobs.json": jobs, "denylist.json": deny,
				"MANIFEST.json": `{"files":{"jobs.json":` + sum(jobs) + `,"denylist.json":` + sum(deny) + `,"../jobs.json":` + sum(jobs) + `}}`},
			[]string{"../jobs.json: listed in MANIFEST.json and not a file of the dump"},
		},
		"listed twice, the last entry counts": {
			map[string]string{"jobs.json": jobs, "denylist.json": deny,
				"MANIFEST.json": `{"files":{"jobs.json":` + sum(jobs) + `,"denylist.json":` + sum(deny) + `,"jobs.json":` + sum("x") + `}}`},
			[]string{"jobs.json: does not match MANIFEST.json"},
		},
		"entry without a hash": {
			map[string]string{"jobs.json": jobs, "denylist.json": deny, "MANIFEST.json": `{"files":{"jobs.json":{},"denylist.json":` + sum(deny) + `}}`},
			[]string{"jobs.json: does not match MANIFEST.json"},
		},
	} {
		if got := gateProblems(t, gateDump(t, c.files)); !slices.Equal(got, c.want) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, c.want)
		}
	}

	// A directory or a link in the dump is not a file the manifest can vouch for.
	dir := gateDump(t, map[string]string{"jobs.json": jobs, "denylist.json": deny})
	if err := os.Mkdir(filepath.Join(dir, "more"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, want := gateProblems(t, dir), []string{"more: not listed in MANIFEST.json"}; !slices.Equal(got, want) {
		t.Errorf("a directory in the dump: %q, want %q", got, want)
	}
	dir = gateDump(t, map[string]string{"jobs.json": jobs, "denylist.json": deny})
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte(jobs), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "linked.json")); err != nil {
		t.Skip("no symlinks here")
	}
	manifest := `{"files":{"jobs.json":` + sum(jobs) + `,"denylist.json":` + sum(deny) + `,"linked.json":` + sum(jobs) + `}}`
	if err := os.WriteFile(filepath.Join(dir, "MANIFEST.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, want := gateProblems(t, dir), []string{"linked.json: listed in MANIFEST.json and not a file of the dump"}; !slices.Equal(got, want) {
		t.Errorf("a link in the dump: %q, want %q", got, want)
	}
}

func TestGateMissingPrevJobsIsNoBreaker(t *testing.T) {
	res, err := Gate("testdata/gate/breaker/new", t.TempDir(), GateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Holds) != 0 {
		t.Errorf("holds without a previous jobs.json: %v", res.Holds)
	}
}

func TestGateOnRealDump(t *testing.T) {
	// A dump written by FromState passes its own gate.
	st := loadGzState(t, "testdata/state-real")
	out := t.TempDir()
	opts := optsFor(registry.ApplyHostsEnforce)
	opts.Delisted = gateDelisted
	opts.IsDelisted = func(id string) bool { return strings.EqualFold(id, gateDelisted[0].ID) }
	if _, err := FromState(st, out, goldenNow, opts); err != nil {
		t.Fatal(err)
	}
	res, err := Gate(out, "", GateOptions{Enforce: true, Delisted: gateDelisted})
	if err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := res.Report(); code != 0 {
		t.Errorf("own dump held: %s", stderr)
	}
}
