package loadgen

import (
	"testing"
	"time"
)

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }

func TestPercentileIsNearestRank(t *testing.T) {
	var v []time.Duration
	for i := 1; i <= 100; i++ {
		v = append(v, ms(i))
	}
	for _, c := range []struct {
		p    float64
		want time.Duration
	}{{0, ms(1)}, {1, ms(1)}, {50, ms(50)}, {90, ms(90)}, {99, ms(99)}, {99.5, ms(100)}, {100, ms(100)}} {
		if got := Percentile(v, c.p); got != c.want {
			t.Errorf("p%v = %v, want %v", c.p, got, c.want)
		}
	}
	if Percentile(nil, 50) != 0 {
		t.Error("an empty set has no percentile")
	}
	if got := Percentile([]time.Duration{ms(7)}, 99); got != ms(7) {
		t.Errorf("one value is every percentile, got %v", got)
	}
	// With 10 values the 99th percentile is the largest: there is no value that 99% are below other than the max.
	ten := []time.Duration{ms(1), ms(2), ms(3), ms(4), ms(5), ms(6), ms(7), ms(8), ms(9), ms(10)}
	if got := Percentile(ten, 99); got != ms(10) {
		t.Errorf("p99 of ten = %v, want the largest", got)
	}
}

func TestSummaryCountsEveryRequestButTimesOnlyTheAnswered(t *testing.T) {
	samples := []Sample{
		{Status: 200, Provider: "a", Latency: ms(10), TTFB: ms(5)},
		{Status: 200, Provider: "b", Latency: ms(30), TTFB: ms(15)},
		{Status: 200, Provider: "a", Latency: ms(20), TTFB: ms(10)},
		{Status: 503, Latency: ms(1)}, // a fast refusal must not pull the percentiles down
		{Err: "connection refused", Latency: ms(1)},
		{Status: 200, Latency: ms(2), Err: "stream ended without [DONE]"},
	}
	s := Summarize(samples)
	if s.Total != 6 || s.OK != 3 {
		t.Fatalf("total %d ok %d", s.Total, s.OK)
	}
	if s.ByStatus["200"] != 3 || s.ByStatus["503"] != 1 || s.ByStatus["error"] != 2 {
		t.Fatalf("by status %v", s.ByStatus)
	}
	if s.ByProvider["a"] != 2 || s.ByProvider["b"] != 1 {
		t.Fatalf("by provider %v", s.ByProvider)
	}
	if s.Min != ms(10) || s.P50 != ms(20) || s.Max != ms(30) || s.TTFBP50 != ms(10) {
		t.Fatalf("%+v", s)
	}
	if got := s.SuccessRate(); got != 0.5 {
		t.Fatalf("success rate %v", got)
	}
	if (Summary{}).SuccessRate() != 1 {
		t.Fatal("nothing sent, nothing failed")
	}
}

func TestBucketsKeepTheGaps(t *testing.T) {
	samples := []Sample{
		{At: ms(100), Status: 200}, {At: ms(900), Status: 200},
		{At: ms(3200), Status: 503},
	}
	b := Buckets(samples, time.Second, 5*time.Second)
	if len(b) != 5 {
		t.Fatalf("%d buckets, want 5 (the span, so a quiet end is visible)", len(b))
	}
	got := []int{b[0].Total, b[1].Total, b[2].Total, b[3].Total, b[4].Total}
	want := []int{2, 0, 0, 1, 0}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("buckets %v, want %v", got, want)
		}
	}
	if b[3].Start != 3*time.Second || b[3].OK != 0 {
		t.Fatalf("%+v", b[3])
	}
	// A sample after the span still gets a bucket.
	if n := len(Buckets([]Sample{{At: 9 * time.Second}}, time.Second, time.Second)); n != 10 {
		t.Fatalf("%d buckets", n)
	}
}

func TestPhasesAreCutAtTheMarkers(t *testing.T) {
	var samples []Sample
	for i := 0; i < 30; i++ {
		s := Sample{At: time.Duration(i) * time.Second, Status: 200}
		if i >= 10 && i < 20 {
			s.Status = 503
		}
		samples = append(samples, s)
	}
	ph := Phases(samples, []Marker{{20 * time.Second, "restored"}, {10 * time.Second, "killed"}}, 30*time.Second)
	if len(ph) != 3 || ph[0].Name != "start" || ph[1].Name != "killed" || ph[2].Name != "restored" {
		t.Fatalf("%+v", ph)
	}
	for i, want := range []float64{1, 0, 1} {
		if ph[i].Total != 10 || ph[i].SuccessRate() != want {
			t.Fatalf("phase %d: %d requests, success %v", i, ph[i].Total, ph[i].SuccessRate())
		}
	}
	if ph[1].From != 10*time.Second || ph[1].To != 20*time.Second {
		t.Fatalf("%+v", ph[1])
	}
}
