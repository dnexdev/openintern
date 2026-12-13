package ats

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/dnexdev/openintern/internal/fetch"
)

// eightfoldStub serves a 25-result search in pages of 10 and answers 429
// to the page at offset 10 for the first throttled requests.
type eightfoldStub struct {
	mu        sync.Mutex
	throttled int
	calls     map[string]int
}

func (s *eightfoldStub) RoundTrip(req *http.Request) (*http.Response, error) {
	start := req.URL.Query().Get("start")
	s.mu.Lock()
	if s.calls == nil {
		s.calls = map[string]int{}
	}
	s.calls[start]++
	throttle := start == "10" && s.throttled > 0
	if throttle {
		s.throttled--
	}
	s.mu.Unlock()
	if throttle {
		// Retry-After: 0 keeps fetch's own retries from sleeping in tests.
		return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"0"}},
			Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
	}
	var n int
	fmt.Sscan(start, &n)
	var pos []string
	for i := n; i < n+10 && i < 25; i++ {
		pos = append(pos, fmt.Sprintf(`{"id":%d,"name":"Software Engineer Intern","locations":["Redmond"],"positionUrl":"/careers/job/%d"}`, i+1, i+1))
	}
	body := `{"data":{"count":25,"positions":[` + strings.Join(pos, ",") + `]}}`
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func TestEightfoldWaitsOutThrottledPage(t *testing.T) {
	// fetch tries each request 3 times; 7 throttled answers need 3 of the
	// adapter's waits, its whole budget.
	stub := &eightfoldStub{throttled: 3*len(eightfoldThrottleWaits) - 2}
	ctx := withoutPacing(fetch.WithRoundTripper(context.Background(), stub))
	jobs, err := Fetch(ctx, "eightfold", "microsoft")
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 25 {
		t.Fatalf("%d jobs, want 25", len(jobs))
	}
}

func TestEightfoldGivesUpWhenThrottlingPersists(t *testing.T) {
	stub := &eightfoldStub{throttled: 1000}
	ctx := withoutPacing(fetch.WithRoundTripper(context.Background(), stub))
	_, err := Fetch(ctx, "eightfold", "microsoft")
	var f *fetch.Failure
	if !errors.As(err, &f) || f.Kind != fetch.KindThrottled {
		t.Fatalf("err = %v, want a throttled failure", err)
	}
	if got, want := stub.calls["10"], 3*(len(eightfoldThrottleWaits)+1); got != want {
		t.Errorf("%d requests for the throttled page, want %d", got, want)
	}
}
