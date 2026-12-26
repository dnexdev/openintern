package registry

import "strings"

// Delisted is one listing pulled by hand.
type Delisted struct {
	ID     string // lowercase job UUID
	Reason string // issue and reason, for the audit trail
}

// delisted are listings pulled by hand: reported closed, wrong, or
// unsafe. They are hidden from the board, API, sitemap and dumps on the next
// deploy, even while ingest can't run. Remove an entry once ingest has
// retired the job. Order is the order of denylist.json.
//
// To take a listing down, add one line here: the job id and the reason.
// Nothing else in the repository has to change with it. The tests that
// publish a dump or render a page work from their own fixed lists.
var delisted = []Delisted{
	{"cbb76a8d-0726-4a2a-b84d-8f359be23a90", "#24 Khan Academy SWE Intern Summer 2027: closed (Greenhouse 404), 2026-10-24"},
}

// normalDelisted is the list with ids as they are compared and published:
// lowercase, without surrounding space. An id pasted in capitals still works.
func normalDelisted(list []Delisted) []Delisted {
	out := make([]Delisted, len(list))
	for i, d := range list {
		out[i] = Delisted{ID: strings.ToLower(strings.TrimSpace(d.ID)), Reason: d.Reason}
	}
	return out
}

// DelistedJobs returns the hand-delisted jobs in denylist.json order.
func DelistedJobs() []Delisted { return normalDelisted(delisted) }

// DelistedSet answers IsDelisted for a list: the ids, compared without
// regard to case.
func DelistedSet(list []Delisted) func(jobID string) bool {
	ids := make(map[string]bool, len(list))
	for _, d := range normalDelisted(list) {
		ids[d.ID] = true
	}
	return func(jobID string) bool { return ids[strings.ToLower(jobID)] }
}

var isDelisted = DelistedSet(delisted)

// IsDelisted reports whether a job id was pulled by hand.
func IsDelisted(jobID string) bool { return isDelisted(jobID) }
