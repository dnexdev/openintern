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
// titles the classifier rejects (so no detail is asked for). refuse decides,
// per request number from 1, whether to answer 429.
type workdayThrottleStub struct {
	mu         sync.Mutex
	total      int
	refuse     func(n int) (refuse bool, retryAfter string)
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
	s.requests = append(s.requests, strings.SplitN(req.URL.Host, ".", 2)[0]+" "+strconv.Itoa(offset))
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
		if refused, retryAfter := s.refuse(n); refused {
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

func gateCtx(g *workdayGate, stub http.RoundTripper) context.Context {
	return withWorkdayGate(fetch.WithRoundTripper(context.Background(), stub), g)
}

// A 429 in the middle of a board is waited out and the same page asked for
// again: the pages already read are kept and the board comes back whole.
func TestWorkdayWaitsOutThrottledPage(t *testing.T) {
	g, clock := testWorkdayGate()
	stub := &workdayThrottleStub{total: 50, refuse: func(n int) (bool, string) { return n == 2, "" }}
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
	stub := &workdayThrottleStub{total: 5, refuse: func(n int) (bool, string) { return n == 1, "90" }}
	if _, err := Fetch(gateCtx(g, stub), "workday", "acme|wd1|Careers"); err != nil {
		t.Fatal(err)
	}
	if len(clock.sleeps) != 1 || clock.sleeps[0] != 90*time.Second {
		t.Fatalf("sleeps %v, want one of 90s", clock.sleeps)
	}
}

// A Retry-After the run cannot sit out closes the gate without another try.
func TestWorkdayStopsOnLongRetryAfter(t *testing.T) {
	g, clock := testWorkdayGate()
	stub := &workdayThrottleStub{total: 5, refuse: func(int) (bool, string) { return true, "3600" }}
	_, err := Fetch(gateCtx(g, stub), "workday", "acme|wd1|Careers")
	var f *fetch.Failure
	if !errors.As(err, &f) || f.Kind != fetch.KindThrottled || f.Status != 429 {
		t.Fatalf("err %v, want the 429", err)
	}
	if len(stub.requests) != 1 || len(clock.sleeps) != 0 {
		t.Fatalf("requests %v sleeps %v, want one request and no wait", stub.requests, clock.sleeps)
	}
}

// When Workday keeps answering 429, the board fails after the cool-downs and
// the boards after it are not asked for at all.
func TestWorkdayStopsAskingAfterRepeatedRefusals(t *testing.T) {
	g, clock := testWorkdayGate()
	stub := &workdayThrottleStub{total: 5, refuse: func(int) (bool, string) { return true, "" }}
	ctx := gateCtx(g, stub)

	_, err := Fetch(ctx, "workday", "acme|wd1|Careers")
	var f *fetch.Failure
	if !errors.As(err, &f) || f.Kind != fetch.KindThrottled || f.Status != 429 {
		t.Fatalf("first board: %v, want the 429", err)
	}
	if len(stub.requests) != len(workdayCoolDowns)+1 {
		t.Fatalf("%d requests, want one per cool-down and the first", len(stub.requests))
	}
	var waited time.Duration
	for _, d := range clock.sleeps {
		waited += d
	}
	var want time.Duration
	for _, d := range workdayCoolDowns {
		want += d
	}
	if waited != want {
		t.Fatalf("waited %s, want %s", waited, want)
	}

	_, err = Fetch(ctx, "workday", "other|wd5|Jobs")
	if !errors.As(err, &f) || f.Kind != fetch.KindThrottled || !strings.Contains(f.Message, "not asked") {
		t.Fatalf("second board: %v, want a throttled failure that says it was not asked", err)
	}
	if len(stub.requests) != len(workdayCoolDowns)+1 {
		t.Fatalf("requests %v: the second board was asked", stub.requests)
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
