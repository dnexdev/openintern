package board

import (
	"os"
	"regexp"
	"testing"
)

// The kill switch example in RUNBOOK.md is what a maintainer copies during an
// incident: it has to be a file the site accepts, with every key it names.
func TestRunbookKillSwitchExampleLoads(t *testing.T) {
	runbook, err := os.ReadFile("../../RUNBOOK.md")
	if err != nil {
		t.Fatal(err)
	}
	block := regexp.MustCompile("(?s)```json\n(.*?)```").FindSubmatch(runbook)
	if block == nil {
		t.Fatal("RUNBOOK.md has no json example for the kill switch")
	}
	ks, err := ParseKillSwitch(block[1])
	if err != nil {
		t.Fatalf("the example in RUNBOOK.md is refused: %v", err)
	}
	if _, ok := ks.Jobs["<job uuid>"]; !ok || len(ks.Companies) != 1 || len(ks.Hosts) != 1 || ks.Maintenance || ks.Message == nil {
		t.Fatalf("the example does not show every key: %+v", ks)
	}
}
