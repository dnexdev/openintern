package ats

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dnexdev/openintern/internal/fetch"
)

// gateClock is a workdayGate's clock and sleep: sleeping moves the clock and
// is recorded, so a test reads the waits without waiting.
type gateClock struct {
	mu     sync.Mutex
	at     time.Time
	sleeps []time.Duration
}

func (c *gateClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *gateClock) sleep(_ context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
	c.sleeps = append(c.sleeps, d)
	return nil
}

func testWorkdayGate() (*workdayGate, *gateClock) {
	clock := &gateClock{at: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)}
	g := newWorkdayGate()
	g.now, g.sleep, g.logf = clock.now, clock.sleep, func(string, ...any) {}
	return g, clock
}

// workdayThrottleStub serves a Workday board of `total` postings whose
// titles the classifier rejects (so no detail is asked for). refuse decides
// whether to answer 429, from the request's number (from 1), its tenant and
// its offset.
type workdayThrottleStub struct {
	mu         sync.Mutex
	total      int
	refuse     func(n int, tenant string, offset int) (refuse bool, retryAfter string)
	requests   []string // "<tenant> <offset>" per request, in order
	inFlight   int
	overlapped bool
}

func (s *workdayThrottleStub) RoundTrip(req *http.Request) (*http.Response, error) {
	raw, _ := io.ReadAll(req.Body)
	offset := 0
	if i := strings.Index(string(raw), `"offset":`); i >= 0 {
		rest := string(raw)[i+len(`"offset":`):]
		offset, _ = strconv.Atoi(rest[:strings.IndexAny(rest, ",}")])
	}
	s.mu.Lock()
	s.inFlight++
	if s.inFlight > 1 {
		s.overlapped = true
	}
	tenant := strings.SplitN(req.URL.Host, ".", 2)[0]
	s.requests = append(s.requests, tenant+" "+strconv.Itoa(offset))
	n := len(s.requests)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inFlight--
		s.mu.Unlock()
	}()

	respond := func(status int, header http.Header, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
	if s.refuse != nil {
		if refused, retryAfter := s.refuse(n, tenant, offset); refused {
			h := http.Header{}
			if retryAfter != "" {
				h.Set("Retry-After", retryAfter)
			}
			return respond(429, h, "")
		}
	}
	var postings []string
	for i := offset; i < s.total && i < offset+20; i++ {
		postings = append(postings, `{"title":"Senior Staff Engineer `+strconv.Itoa(i)+`","externalPath":"/job/Toronto/Staff_R`+strconv.Itoa(i)+`","locationsText":"Toronto"}`)
	}
	return respond(200, http.Header{"Content-Type": {"application/json"}},
		`{"total":`+strconv.Itoa(s.total)+`,"jobPostings":[`+strings.Join(postings, ",")+`]}`)
}

// gateCtx reads boards whole, page after page, so these tests can count
// pages. The gate is the same for a searched board
// (TestWorkdaySearchGoesThroughTheGate).
func gateCtx(g *workdayGate, stub http.RoundTripper) context.Context {
	return withWholeWorkdayBoard(withWorkdayGate(fetch.WithRoundTripper(context.Background(), stub), g))
}

// A 429 in the middle of a board is waited out and the same page asked for
// again: the pages already read are kept and the board comes back whole.
func TestWorkdayWaitsOutThrottledPage(t *testing.T) {
	g, clock := testWorkdayGate()
	stub := &workdayThrottleStub{total: 50, refuse: func(n int, _ string, _ int) (bool, string) { return n == 2, "" }}
	jobs, err := Fetch(gateCtx(g, stub), "workday", "acme|wd1|Careers")
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 50 {
		t.Fatalf("%d jobs, want all 50", len(jobs))
	}
	want := []string{"acme 0", "acme 20", "acme 20", "acme 40"}
	if strings.Join(stub.requests, ",") != strings.Join(want, ",") {
		t.Fatalf("requests %v, want %v", stub.requests, want)
	}
	// One second after the first page, the first cool-down after the 429,
	// then the doubled pause before the last page.
	wantSleeps := []time.Duration{workdayInterval, workdayCoolDowns[0], 2 * workdayInterval}
	if len(clock.sleeps) != len(wantSleeps) {
		t.Fatalf("sleeps %v, want %v", clock.sleeps, wantSleeps)
	}
	for i, d := range wantSleeps {
		if clock.sleeps[i] != d {
			t.Fatalf("sleeps %v, want %v", clock.sleeps, wantSleeps)
		}
	}
}

// A Retry-After longer than the cool-down is the wait.
func TestWorkdayHonoursRetryAfter(t *testing.T) {
	g, clock := testWorkdayGate()
	stub := &workdayThrottleStub{total: 25, refuse: func(n int, _ string, _ int) (bool, string) { return n == 2, "150" }}
	if _, err := Fetch(gateCtx(g, stub), "workday", "acme|wd1|Careers"); err != nil {
		t.Fatal(err)
	}
	if len(clock.sleeps) != 2 || clock.sleeps[1] != 150*time.Second {
		t.Fatalf("sleeps %v, want the pause and then 150s", clock.sleeps)
	}
}

func wantThrottled(t *testing.T, err error, status int, messagePart string) {
	t.Helper()
	var f *fetch.Failure
	if !errors.As(err, &f) || f.Kind != fetch.KindThrottled || f.Status != status || !strings.Contains(f.Message, messagePart) {
		t.Fatalf("err %v, want a throttled failure with status %d that says %q", err, status, messagePart)
	}
}

// A tenant that answers 429 to its first request of the run is asked once,
// with no wait, and left alone. The boards after it are still read. This is
// run 581: the first board refused and no other board was asked.
func TestWorkdayRefusedBoardDoesNotStopTheOthers(t *testing.T) {
	g, clock := testWorkdayGate()
	stub := &workdayThrottleStub{total: 5, refuse: func(_ int, tenant string, _ int) (bool, string) { return tenant == "abb", "" }}
	ctx := gateCtx(g, stub)

	_, err := Fetch(ctx, "workday", "abb|wd3|external_career_page")
	wantThrottled(t, err, 429, "HTTP 429")
	jobs, err := Fetch(ctx, "workday", "acme|wd1|Careers")
	if err != nil || len(jobs) != 5 {
		t.Fatalf("second board: %d jobs, %v; want its 5 jobs", len(jobs), err)
	}
	// Another site of the refused tenant is not asked.
	_, err = Fetch(ctx, "workday", "abb|wd3|students")
	wantThrottled(t, err, 0, "not asked")

	want := []string{"abb 0", "acme 0"}
	if strings.Join(stub.requests, ",") != strings.Join(want, ",") {
		t.Fatalf("requests %v, want %v", stub.requests, want)
	}
	if len(clock.sleeps) != 1 || clock.sleeps[0] != workdayInterval {
		t.Fatalf("sleeps %v, want only the pause between the two requests", clock.sleeps)
	}
}

// A tenant that keeps answering 429 part-way through a board fails that
// board after the cool-downs. The next board is still read.
func TestWorkdayBoardFailsAfterRepeatedRefusals(t *testing.T) {
	g, clock := testWorkdayGate()
	stub := &workdayThrottleStub{total: 50, refuse: func(_ int, tenant string, offset int) (bool, string) {
		return tenant == "acme" && offset > 0, ""
	}}
	ctx := gateCtx(g, stub)

	_, err := Fetch(ctx, "workday", "acme|wd1|Careers")
	wantThrottled(t, err, 429, "HTTP 429")
	if len(stub.requests) != 1+len(workdayCoolDowns)+1 {
		t.Fatalf("requests %v, want the first page, then the second once per cool-down and once more", stub.requests)
	}
	var waited, want time.Duration
	for _, d := range clock.sleeps[1:] {
		waited += d
	}
	for _, d := range workdayCoolDowns {
		want += d
	}
	if waited != want {
		t.Fatalf("waited %s on the refused page, want %s", waited, want)
	}

	jobs, err := Fetch(ctx, "workday", "other|wd5|Jobs")
	if err != nil || len(jobs) != 50 {
		t.Fatalf("next board: %d jobs, %v; want its 50 jobs", len(jobs), err)
	}
}

// One run waits for many boards: 20 that each refuse a page for 80 s are all
// read, and nothing is asked of Workday during a wait. The waiting still ends
// at the budget: a run where every board is refused drops the later ones.
func TestWorkdayWaitsForManyBoards(t *testing.T) {
	for _, tc := range []struct{ boards, wantRead int }{
		{20, 20},
		{40, int(workdayCoolDownBudget / workdayCoolDowns[0])},
	} {
		g, clock := testWorkdayGate()
		refusedAt := map[string]time.Time{}
		stub := &workdayThrottleStub{total: 50, refuse: func(_ int, tenant string, offset int) (bool, string) {
			if offset == 0 {
				return false, ""
			}
			if refusedAt[tenant].IsZero() {
				refusedAt[tenant] = clock.now()
			}
			return clock.now().Sub(refusedAt[tenant]) < 80*time.Second, ""
		}}
		ctx := gateCtx(g, stub)
		read := 0
		for i := range tc.boards {
			if _, err := Fetch(ctx, "workday", "t"+strconv.Itoa(i)+"|wd1|Careers"); err == nil {
				read++
			} else {
				wantThrottled(t, err, 429, "HTTP 429")
			}
		}
		if read != tc.wantRead {
			t.Errorf("%d of %d boards read, want %d", read, tc.boards, tc.wantRead)
		}
		// One refusal per board that was read: the first wait is enough.
		if want := 4*read + 2*(tc.boards-read); len(stub.requests) != want {
			t.Errorf("%d requests for %d boards, want %d", len(stub.requests), tc.boards, want)
		}
		if g.cooled > workdayCoolDownBudget {
			t.Errorf("waited %s, want at most %s", g.cooled, workdayCoolDownBudget)
		}
	}
}

// A Retry-After the run cannot sit out fails the board without another try.
func TestWorkdayLongRetryAfterFailsBoard(t *testing.T) {
	g, clock := testWorkdayGate()
	stub := &workdayThrottleStub{total: 50, refuse: func(_ int, _ string, offset int) (bool, string) { return offset > 0, "3600" }}
	_, err := Fetch(gateCtx(g, stub), "workday", "acme|wd1|Careers")
	wantThrottled(t, err, 429, "HTTP 429")
	if len(stub.requests) != 2 || len(clock.sleeps) != 1 {
		t.Fatalf("requests %v sleeps %v, want two requests and only the pause between them", stub.requests, clock.sleeps)
	}
}

// When tenant after tenant refuses its first request, it is the client that
// Workday refuses: the gate closes and the rest are not asked.
func TestWorkdayStopsWhenEveryBoardRefuses(t *testing.T) {
	g, _ := testWorkdayGate()
	stub := &workdayThrottleStub{total: 5, refuse: func(int, string, int) (bool, string) { return true, "" }}
	ctx := gateCtx(g, stub)
	for i := 0; i < workdayRefusedInARow; i++ {
		_, err := Fetch(ctx, "workday", "t"+strconv.Itoa(i)+"|wd1|Careers")
		wantThrottled(t, err, 429, "HTTP 429")
	}
	_, err := Fetch(ctx, "workday", "last|wd1|Careers")
	wantThrottled(t, err, 0, "not asked")
	if len(stub.requests) != workdayRefusedInARow {
		t.Fatalf("%d requests, want one per tenant up to the limit", len(stub.requests))
	}
}

// A board that answers between refused ones restarts the count.
func TestWorkdayAnswerResetsRefusedStreak(t *testing.T) {
	g, _ := testWorkdayGate()
	stub := &workdayThrottleStub{total: 5, refuse: func(_ int, tenant string, _ int) (bool, string) { return tenant != "ok", "" }}
	ctx := gateCtx(g, stub)
	for i := 0; i < 2*workdayRefusedInARow; i++ {
		if i == workdayRefusedInARow-1 {
			if _, err := Fetch(ctx, "workday", "ok|wd1|Careers"); err != nil {
				t.Fatal(err)
			}
			continue
		}
		_, err := Fetch(ctx, "workday", "t"+strconv.Itoa(i)+"|wd1|Careers")
		wantThrottled(t, err, 429, "HTTP 429")
	}
}

// A throttled detail fails the board instead of storing the posting without
// its description.
func TestWorkdayThrottledDetailFailsBoard(t *testing.T) {
	g, _ := testWorkdayGate()
	stub := &refuseDetails{}
	_, err := Fetch(gateCtx(g, stub), "workday", "acme|wd1|Careers")
	var f *fetch.Failure
	if !errors.As(err, &f) || f.Kind != fetch.KindThrottled {
		t.Fatalf("err %v, want throttled", err)
	}
}

type refuseDetails struct{}

func (refuseDetails) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Request: req, Body: io.NopCloser(strings.NewReader(
			`{"total":1,"jobPostings":[{"title":"Software Engineering Intern","externalPath":"/job/Toronto/SWE-Intern_R1","locationsText":"Toronto"}]}`))}, nil
	}
	return &http.Response{StatusCode: 429, Header: http.Header{}, Request: req, Body: io.NopCloser(strings.NewReader(""))}, nil
}

// Boards read side by side still send Workday one request at a time, each
// at least workdayInterval after the one before.
func TestWorkdayOneRequestAtATime(t *testing.T) {
	g, clock := testWorkdayGate()
	stub := &workdayThrottleStub{total: 45}
	ctx := gateCtx(g, stub)
	tokens := []string{"a|wd1|Careers", "b|wd3|Careers", "c|wd5|Careers", "d|wd1|Careers"}
	var wg sync.WaitGroup
	errs := make([]error, len(tokens))
	for i, token := range tokens {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = Fetch(ctx, "workday", token)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("%s: %v", tokens[i], err)
		}
	}
	if stub.overlapped {
		t.Fatal("two Workday requests were in flight at once")
	}
	if len(stub.requests) != 12 {
		t.Fatalf("%d requests, want 3 pages for each of 4 boards", len(stub.requests))
	}
	// Each board is read from first page to last before the next starts.
	for i := 0; i < len(stub.requests); i += 3 {
		tenant := strings.Fields(stub.requests[i])[0]
		for k, offset := range []string{"0", "20", "40"} {
			if stub.requests[i+k] != tenant+" "+offset {
				t.Fatalf("requests %v: boards were interleaved", stub.requests)
			}
		}
	}
	if len(clock.sleeps) != 11 {
		t.Fatalf("%d pauses, want one before every request but the first", len(clock.sleeps))
	}
	for _, d := range clock.sleeps {
		if d != workdayInterval {
			t.Fatalf("pauses %v, want %s each", clock.sleeps, workdayInterval)
		}
	}
}

// A network error or a 5xx is asked again a bounded number of times; a 404
// is not.
func TestWorkdayRetriesServerErrorsOnly(t *testing.T) {
	for _, tc := range []struct {
		status       int
		wantRequests int
	}{{503, 1 + workdayNetworkRetries}, {404, 1}} {
		g, _ := testWorkdayGate()
		n := 0
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			n++
			return &http.Response{StatusCode: tc.status, Header: http.Header{}, Request: req, Body: io.NopCloser(strings.NewReader(""))}, nil
		})
		if _, err := Fetch(gateCtx(g, rt), "workday", "acme|wd1|Careers"); err == nil {
			t.Fatalf("status %d: no error", tc.status)
		}
		if n != tc.wantRequests {
			t.Fatalf("status %d: %d requests, want %d", tc.status, n, tc.wantRequests)
		}
	}
}

// The run stops asking Workday once its time for Workday is used up.
func TestWorkdayRunBudget(t *testing.T) {
	g, clock := testWorkdayGate()
	stub := &workdayThrottleStub{total: 5}
	ctx := gateCtx(g, stub)
	if _, err := Fetch(ctx, "workday", "acme|wd1|Careers"); err != nil {
		t.Fatal(err)
	}
	clock.sleep(ctx, workdayRunBudget+time.Second)
	_, err := Fetch(ctx, "workday", "other|wd5|Jobs")
	var f *fetch.Failure
	if !errors.As(err, &f) || f.Kind != fetch.KindThrottled || !strings.Contains(f.Message, "not asked") {
		t.Fatalf("err %v, want a failure that says it was not asked", err)
	}
	if len(stub.requests) != 1 {
		t.Fatalf("requests %v, want only the first board's", stub.requests)
	}
}

// A tenant left alone is asked again once it has been for the gap, and left
// alone again at one more 429. One that asked for a longer wait is not asked.
func TestWorkdayAskAgain(t *testing.T) {
	const gap = 40 * time.Minute
	g, clock := testWorkdayGate()
	stub := &workdayThrottleStub{total: 5, refuse: func(n int, tenant string, _ int) (bool, string) {
		return n <= 3, map[bool]string{true: "3000"}[tenant == "long"]
	}}
	ctx := gateCtx(g, stub)
	ask := func(tenant string) error {
		_, err := Fetch(ctx, "workday", tenant+"|wd1|Careers")
		return err
	}
	wantThrottled(t, ask("acme"), 429, "HTTP 429")
	refused := clock.now()
	wantThrottled(t, ask("long"), 429, "HTTP 429")

	if !g.askAgain(refused.Add(gap-time.Second), gap) {
		t.Fatal("the run may not ask Workday again")
	}
	wantThrottled(t, ask("acme"), 0, "not asked")
	clock.sleep(ctx, gap)
	g.askAgain(clock.now(), gap)
	wantThrottled(t, ask("acme"), 429, "HTTP 429")
	wantThrottled(t, ask("acme"), 0, "not asked")
	clock.sleep(ctx, gap)
	g.askAgain(clock.now(), gap)
	if err := ask("acme"); err != nil {
		t.Fatal(err)
	}
	wantThrottled(t, ask("long"), 0, "not asked")
	if want := "acme 0,long 0,acme 0,acme 0"; strings.Join(stub.requests, ",") != want {
		t.Fatalf("requests %v, want %s", stub.requests, want)
	}
	if g.askAgain(g.started.Add(workdayRunBudget+time.Second), gap) {
		t.Fatal("asking again after the run's time for Workday")
	}
}

// A tenant left alone part-way through a board starts afresh when it is asked
// again: a 429 to its first request is not waited out.
func TestWorkdayAskAgainStartsAfresh(t *testing.T) {
	const gap = 40 * time.Minute
	g, clock := testWorkdayGate()
	stub := &workdayThrottleStub{total: 50, refuse: func(n int, _ string, _ int) (bool, string) { return n > 1, "" }}
	ctx := gateCtx(g, stub)
	_, err := Fetch(ctx, "workday", "acme|wd1|Careers")
	wantThrottled(t, err, 429, "HTTP 429")
	asked, waited := len(stub.requests), g.cooled
	clock.sleep(ctx, gap)
	g.askAgain(clock.now(), gap)
	_, err = Fetch(ctx, "workday", "acme|wd1|Careers")
	wantThrottled(t, err, 429, "HTTP 429")
	if len(stub.requests) != asked+1 || g.cooled != waited {
		t.Fatalf("%d more requests and %s more waiting, want one and none", len(stub.requests)-asked, g.cooled-waited)
	}
}

// Rows of refusals are longer among tenants that have refused before, so the
// gate closes at twice the row when asking again. Closed, it stays closed.
func TestWorkdayAskAgainStopsWhenEveryBoardRefuses(t *testing.T) {
	const gap = 20 * time.Minute // three rounds stay within the run's time
	g, clock := testWorkdayGate()
	stub := &workdayThrottleStub{total: 5, refuse: func(int, string, int) (bool, string) { return true, "" }}
	ctx := gateCtx(g, stub)
	for round := range 3 {
		if round > 0 && !g.askAgain(clock.now(), gap) {
			t.Fatalf("round %d: the run may not ask Workday again", round)
		}
		for i := range workdayRefusedInARow - 1 {
			Fetch(ctx, "workday", "t"+strconv.Itoa(i)+"|wd1|Careers")
		}
		clock.sleep(ctx, gap)
	}
	if want := 2 * workdayRefusedInARow; len(stub.requests) != want {
		t.Fatalf("%d requests, want %d", len(stub.requests), want)
	}
	if g.askAgain(clock.now(), gap) {
		t.Fatal("a closed gate let the run ask again")
	}
}
