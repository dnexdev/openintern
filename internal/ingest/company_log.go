package ingest

import (
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// companyLogMu keeps lines whole when companies finish at the same moment.
var companyLogMu sync.Mutex

// CompanyLogLine is the line the ingest log gets for one company:
//
//	[ingest] stripe ats=greenhouse requests=3 elapsed=1.234s
//
// requests is every HTTP request sent for the company's boards, retries and
// redirects included; elapsed is the wall time its boards took, waits
// included. It holds the registry's slug and ATS name and two numbers, never
// a URL, a header or an error message.
func CompanyLogLine(slug, ats string, requests int64, elapsed time.Duration) string {
	return fmt.Sprintf("[ingest] %s ats=%s requests=%d elapsed=%.3fs\n", slug, ats, requests, elapsed.Seconds())
}

// logCompany writes a company's line to w; a nil w logs nothing. It runs
// deferred, so a failed or panicking fetch is logged too.
func logCompany(w io.Writer, slug, ats string, requests *atomic.Int64, start time.Time) {
	if w == nil {
		return
	}
	line := CompanyLogLine(slug, ats, requests.Load(), time.Since(start))
	companyLogMu.Lock()
	defer companyLogMu.Unlock()
	io.WriteString(w, line)
}
