package proven

import (
	"math/rand"
	"testing"
	"time"
)

func expectRangePanic(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if p := recover(); p == nil {
			t.Fatal("expected RangeError panic")
		} else if _, ok := p.(*RangeError); !ok {
			t.Fatalf("expected RangeError, got %T: %v", p, p)
		}
	}()
	fn()
}

func oldApplyBy(term string, year int) time.Time {
	switch term {
	case "summer":
		return time.Date(year, 4, 30, 23, 59, 59, 0, time.UTC)
	case "fall":
		return time.Date(year, 8, 31, 23, 59, 59, 0, time.UTC)
	case "winter", "spring":
		return time.Date(year-1, 12, 31, 23, 59, 59, 0, time.UTC)
	default:
		return time.Date(year, 12, 31, 23, 59, 59, 0, time.UTC)
	}
}

func oldFresh(termYears []TermYearLike, anchor, now time.Time) bool {
	if len(termYears) != 0 {
		for _, ty := range termYears {
			if !oldApplyBy(ty.Term, ty.Year).Before(now) {
				return true
			}
		}
		return false
	}
	return now.Sub(anchor) <= time.Duration(MaxAgeDaysNoTerm)*24*time.Hour
}

func TestFreshnessWrapperReferenceReplay(t *testing.T) {
	r := rand.New(rand.NewSource(42))
	terms := []string{"summer", "fall", "winter", "spring"}
	for i := 0; i < 2_000; i++ {
		termYears := make([]TermYearLike, r.Intn(3))
		for j := range termYears {
			termYears[j] = TermYearLike{Term: terms[r.Intn(len(terms))], Year: 2024 + r.Intn(4)}
		}
		now := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(r.Intn(3*365))*24*time.Hour + time.Duration(r.Int63n(int64(24*time.Hour))))
		anchor := now.Add(-time.Duration(r.Intn(300)-50) * 24 * time.Hour)
		facts := FreshnessFacts{TermYears: termYears, Anchor: anchor, Now: now}
		want := oldFresh(termYears, anchor, now)
		if IsFresh(facts) != want || IsStale(facts) == want || IsPublic(0, facts) || IsPublic(int64(1+r.Intn(3)), facts) != want {
			t.Fatalf("freshness mismatch at case %d", i)
		}
	}
	for _, tc := range []struct {
		term string
		year int
		iso  string
	}{{"summer", 2026, "2026-04-30T23:59:59Z"}, {"fall", 2026, "2026-08-31T23:59:59Z"}, {"winter", 2027, "2026-12-31T23:59:59Z"}, {"spring", 2027, "2026-12-31T23:59:59Z"}, {"autumnal", 2026, "2026-12-31T23:59:59Z"}, {"constructor", 2026, "2026-12-31T23:59:59Z"}} {
		if got := ApplyByDate(TermYearLike{Term: tc.term, Year: tc.year}).Format(time.RFC3339); got != tc.iso {
			t.Errorf("%s: got %s want %s", tc.term, got, tc.iso)
		}
	}
	end := ApplyByDate(TermYearLike{Term: "summer", Year: 2026})
	if !IsFresh(FreshnessFacts{TermYears: []TermYearLike{{Term: "summer", Year: 2026}}, Anchor: end, Now: end}) {
		t.Fatal("term not fresh at final instant")
	}
	if !IsStale(FreshnessFacts{TermYears: []TermYearLike{{Term: "summer", Year: 2026}}, Anchor: end, Now: end.Add(time.Millisecond)}) {
		t.Fatal("term not stale one millisecond later")
	}
	expectRangePanic(t, func() { IsFresh(FreshnessFacts{Anchor: time.UnixMilli(-1), Now: time.Now()}) })
	expectRangePanic(t, func() { IsFresh(FreshnessFacts{Anchor: time.UnixMilli(NatLimit), Now: time.Now()}) })
	seen := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	if IsStaleByLastSeen(seen, seen.Add(14*24*time.Hour)) || !IsStaleByLastSeen(seen, seen.Add(14*24*time.Hour+time.Millisecond)) {
		t.Fatal("last-seen boundary mismatch")
	}
}

// Four edge cases that the laws and the model vectors do not reach. Each
// line is the only test of what its comment says.
func TestEdgeCasesOutsideTheVectors(t *testing.T) {
	// A negative posting count is not a count.
	expectRangePanic(t, func() { NeedsPicker(-1, 0) })
	// Nor is a negative number of earlier empty runs.
	expectRangePanic(t, func() { ShouldRetireJob(BoardRunListed, -1, JobSightingGone) })
	// A count of 2^48 or more is a RangeError, not some other error.
	expectRangePanic(t, func() { SumFunnels([]FunnelCounts{{Fetched: int64ptr(NatLimit)}}) })
	// The zero-match marker is the whole word.
	if IsZeroMatchRun("zero_matc") {
		t.Error(`"zero_matc" read as a zero-match run`)
	}
}
