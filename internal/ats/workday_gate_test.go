package ats

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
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
	stub := &workdayThrottleStub{total: 25, refuse: func(n int, _ string, _ int) (bool, string) { return n == 2, "90" }}
	if _, err := Fetch(gateCtx(g, stub), "workday", "acme|wd1|Careers"); err != nil {
		t.Fatal(err)
	}
	if len(clock.sleeps) != 2 || clock.sleeps[1] != 90*time.Second {
		t.Fatalf("sleeps %v, want the pause and then 90s", clock.sleeps)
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
	if len(clock.sleeps) != 11 {
		t.Fatalf("%d pauses, want one before every request but the first", len(clock.sleeps))
	}
	for _, d := range clock.sleeps {
		if d != workdayInterval {
			t.Fatalf("pauses %v, want %s each", clock.sleeps, workdayInterval)
		}
	}
}

// pagedBoards is a Workday where every tenant holds 50 postings, and a page
// past the first is refused for the first 80 s after the tenant's first
// refusal: the 30 s wait is too short, the 60 s after it is enough. That is
// what the runs of December 2026 saw. It records when each request arrived.
type pagedBoards struct {
	workdayThrottleStub
	throttled func(tenant string) bool
	refusedAt map[string]time.Time
	asked     map[string][]time.Time
}

func newPagedBoards(throttled func(tenant string) bool) *pagedBoards {
	b := &pagedBoards{throttled: throttled, refusedAt: map[string]time.Time{}, asked: map[string][]time.Time{}}
	b.total = 50
	b.refuse = func(_ int, tenant string, offset int) (bool, string) {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.asked[tenant] = append(b.asked[tenant], time.Now())
		if offset == 0 || !b.throttled(tenant) {
			return false, ""
		}
		if b.refusedAt[tenant].IsZero() {
			b.refusedAt[tenant] = time.Now()
		}
		return time.Since(b.refusedAt[tenant]) < 80*time.Second, ""
	}
	return b
}

// readBoards reads the boards `at once` at a time, in order, as ingest does.
func readBoards(ctx context.Context, tokens []string, atOnce int) []error {
	errs := make([]error, len(tokens))
	next := make(chan int, len(tokens))
	for i := range tokens {
		next <- i
	}
	close(next)
	var wg sync.WaitGroup
	for range atOnce {
		wg.Go(func() {
			for i := range next {
				jobs, err := Fetch(ctx, "workday", tokens[i])
				if err == nil && len(jobs) != 50 {
					err = errors.New(tokens[i] + ": " + strconv.Itoa(len(jobs)) + " jobs, want 50")
				}
				errs[i] = err
			}
		})
	}
	wg.Wait()
	return errs
}

func quietWorkdayGate() *workdayGate {
	g := newWorkdayGate()
	g.logf = func(string, ...any) {}
	return g
}

// While one tenant waits out a 429 the other is read to its end, still one
// request at a time and an interval apart; then the first is read whole too.
func TestWorkdayWaitingTenantDoesNotHoldUpTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := newPagedBoards(func(tenant string) bool { return tenant == "slow" })
		start := time.Now()
		for i, err := range readBoards(gateCtx(quietWorkdayGate(), stub), []string{"slow|wd1|Careers", "quick|wd1|Careers"}, 2) {
			if err != nil {
				t.Fatalf("board %d: %v", i, err)
			}
		}
		if last := stub.asked["quick"][2].Sub(start); last >= workdayCoolDowns[0] {
			t.Errorf("the other board's last page was asked for after %s, want before the first wait ends", last)
		}
		if n := len(stub.asked["slow"]); n != 5 {
			t.Errorf("%d requests to the waiting tenant, want 3 pages and 2 refusals", n)
		}
		if stub.overlapped {
			t.Error("two Workday requests were in flight at once")
		}
		var all []time.Time
		for _, at := range stub.asked {
			all = append(all, at...)
		}
		slices.SortFunc(all, time.Time.Compare)
		for i := 1; i < len(all); i++ {
			if d := all[i].Sub(all[i-1]); d < workdayInterval {
				t.Errorf("requests %s apart, want at least %s", d, workdayInterval)
			}
		}
	})
}

// Each tenant has its own waiting budget. 24 boards that each need 90 s add
// up to 36 minutes; with one 15-minute budget for the run, the boards after
// the tenth were dropped half-read.
func TestWorkdayWaitingBudgetIsPerTenant(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := newPagedBoards(func(string) bool { return true })
		var tokens []string
		for i := range 24 {
			tokens = append(tokens, "t"+strconv.Itoa(i)+"|wd1|Careers")
		}
		start := time.Now()
		for i, err := range readBoards(gateCtx(quietWorkdayGate(), stub), tokens, cap(workdaySlots)) {
			if err != nil {
				t.Errorf("board %d: %v", i, err)
			}
		}
		if took := time.Since(start); took > workdayCoolDownBudget {
			t.Errorf("took %s: the waits were not side by side", took)
		}
	})
}

// A tenant that spends its own budget is dropped; the next one still waits.
func TestWorkdayTenantBudgetRunsOut(t *testing.T) {
	g, _ := testWorkdayGate()
	// Every page past the first is refused three times before it is given.
	refused := map[string]int{}
	stub := &workdayThrottleStub{total: 200, refuse: func(_ int, tenant string, offset int) (bool, string) {
		if tenant != "acme" || offset == 0 {
			return false, ""
		}
		key := strconv.Itoa(offset)
		refused[key]++
		return refused[key] <= 3, ""
	}}
	_, err := Fetch(gateCtx(g, stub), "workday", "acme|wd1|Careers")
	wantThrottled(t, err, 429, "HTTP 429")
	const acme = "acme.wd1.myworkdayjobs.com"
	if g.cooled[acme] < 10*time.Minute || g.cooled[acme] > workdayCoolDownBudget || g.left[acme] == "" {
		t.Fatalf("waited %s (left: %q), want most of %s and the tenant left alone", g.cooled[acme], g.left[acme], workdayCoolDownBudget)
	}
	// The next tenant's 429 is waited out as if nothing had happened.
	next := &workdayThrottleStub{total: 50, refuse: func(n int, _ string, _ int) (bool, string) { return n == 2, "" }}
	if jobs, err := Fetch(gateCtx(g, next), "workday", "other|wd5|Jobs"); err != nil || len(jobs) != 50 {
		t.Fatalf("next tenant: %d jobs, %v; want its 50 jobs", len(jobs), err)
	}
}

// Another site of a waiting tenant waits with it.
func TestWorkdaySitesOfAWaitingTenantWaitTogether(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := newPagedBoards(func(string) bool { return true })
		for i, err := range readBoards(gateCtx(quietWorkdayGate(), stub), []string{"acme|wd1|Careers", "acme|wd1|Students"}, 2) {
			if err != nil {
				t.Fatalf("site %d: %v", i, err)
			}
		}
		at := stub.asked["acme"]
		for i := 1; i < len(at); i++ {
			refused := stub.refusedAt["acme"]
			if at[i].After(refused) && at[i].Before(refused.Add(workdayCoolDowns[0])) {
				t.Errorf("asked %s after the refusal, want the tenant left alone for %s", at[i].Sub(refused), workdayCoolDowns[0])
			}
		}
	})
}

// A cancelled run stops queueing for the gate at once.
func TestWorkdayGateStopsWhenCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := newPagedBoards(func(string) bool { return true })
		ctx, cancel := context.WithCancel(gateCtx(quietWorkdayGate(), stub))
		time.AfterFunc(10*time.Second, cancel)
		start := time.Now()
		for i, err := range readBoards(ctx, []string{"a|wd1|Careers", "b|wd1|Careers", "c|wd1|Careers"}, 3) {
			if !errors.Is(err, context.Canceled) {
				t.Errorf("board %d: %v, want cancelled", i, err)
			}
		}
		if took := time.Since(start); took != 10*time.Second {
			t.Errorf("returned after %s, want at the cancel", took)
		}
	})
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
