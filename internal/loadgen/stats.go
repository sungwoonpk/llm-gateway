// Package loadgen sends requests at a fixed rate and measures what comes back.
//
// The generator is open-loop: request i is scheduled for i/rate seconds after the start whether or not the earlier
// ones have been answered, and its latency is counted from that scheduled moment. A closed loop (send, wait, send)
// slows down exactly when the system under test does, so a stall shows up as one slow request instead of the many
// that would really have waited behind it. Measuring from the schedule keeps the stall visible; the same flaw is known
// as coordinated omission.
package loadgen

import (
	"math"
	"slices"
	"sort"
	"strconv"
	"time"
)

// Sample is what happened to one request.
type Sample struct {
	// At is when the request was scheduled, from the start of the run.
	At time.Duration
	// Latency runs from the scheduled moment to the end of the response body. TTFB runs to the first byte of it.
	Latency, TTFB time.Duration
	// Status is the HTTP status, or 0 when no response came (Err says why).
	Status   int
	Provider string // from the X-Gateway-Provider header, empty when there was none
	Attempts int    // from X-Gateway-Attempts
	Err      string
}

// OK reports whether the request was answered with a 2xx.
func (s Sample) OK() bool { return s.Status >= 200 && s.Status < 300 && s.Err == "" }

// Percentile is the nearest-rank percentile of a sorted slice: the smallest value that at least p percent of the
// values are not above. It is exact, not an estimate, because every sample is kept.
func Percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(p / 100 * float64(len(sorted))))
	return sorted[min(max(rank, 1), len(sorted))-1]
}

// Summary describes a set of samples.
type Summary struct {
	Total, OK  int
	ByStatus   map[string]int // "200", "503", "error"
	ByProvider map[string]int // only answered requests
	Min, P50   time.Duration
	P90, P99   time.Duration
	Max        time.Duration
	TTFBP50    time.Duration
	TTFBP90    time.Duration
	TTFBP99    time.Duration
}

// SuccessRate is the share of requests that were answered, between 0 and 1. It is 1 for an empty set, which has
// nothing that failed.
func (s Summary) SuccessRate() float64 {
	if s.Total == 0 {
		return 1
	}
	return float64(s.OK) / float64(s.Total)
}

// Summarize computes the summary of the answered requests' latencies and counts every request. Latencies of failed
// requests are left out of the percentiles: a refusal that comes back in a millisecond would otherwise make a
// gateway that fails everything look fast.
func Summarize(samples []Sample) Summary {
	s := Summary{Total: len(samples), ByStatus: map[string]int{}, ByProvider: map[string]int{}}
	var lat, ttfb []time.Duration
	for _, x := range samples {
		switch {
		case x.Err != "":
			s.ByStatus["error"]++
		default:
			s.ByStatus[strconv.Itoa(x.Status)]++
		}
		if !x.OK() {
			continue
		}
		s.OK++
		if x.Provider != "" {
			s.ByProvider[x.Provider]++
		}
		lat = append(lat, x.Latency)
		ttfb = append(ttfb, x.TTFB)
	}
	slices.Sort(lat)
	slices.Sort(ttfb)
	if len(lat) > 0 {
		s.Min, s.Max = lat[0], lat[len(lat)-1]
	}
	s.P50, s.P90, s.P99 = Percentile(lat, 50), Percentile(lat, 90), Percentile(lat, 99)
	s.TTFBP50, s.TTFBP90, s.TTFBP99 = Percentile(ttfb, 50), Percentile(ttfb, 90), Percentile(ttfb, 99)
	return s
}

// Bucket is one slice of the timeline.
type Bucket struct {
	Start time.Duration
	Summary
}

// Buckets groups the samples by the second (or other width) they were scheduled in. Empty trailing buckets up to
// span are included so that a gap in the traffic is visible as a gap.
func Buckets(samples []Sample, width, span time.Duration) []Bucket {
	if width <= 0 {
		width = time.Second
	}
	n := int((span + width - 1) / width)
	for _, x := range samples {
		n = max(n, int(x.At/width)+1)
	}
	groups := make([][]Sample, n)
	for _, x := range samples {
		i := int(x.At / width)
		groups[i] = append(groups[i], x)
	}
	out := make([]Bucket, n)
	for i, g := range groups {
		out[i] = Bucket{Start: time.Duration(i) * width, Summary: Summarize(g)}
	}
	return out
}

// Marker is something that happened during the run at a known time, such as a provider being taken down.
type Marker struct {
	At    time.Duration
	Label string
}

// Phase is the stretch between two markers, with the summary of the requests scheduled in it.
type Phase struct {
	Name     string
	From, To time.Duration
	Summary
}

// Phases cuts a run at the markers. The first phase has the name start, and each later one is named for the marker
// that opened it. Markers are sorted by time first.
func Phases(samples []Sample, markers []Marker, span time.Duration) []Phase {
	ms := slices.Clone(markers)
	sort.SliceStable(ms, func(i, j int) bool { return ms[i].At < ms[j].At })
	bounds := []Marker{{0, "start"}}
	bounds = append(bounds, ms...)
	out := make([]Phase, len(bounds))
	for i, b := range bounds {
		to := span
		if i+1 < len(bounds) {
			to = bounds[i+1].At
		}
		var in []Sample
		for _, x := range samples {
			if x.At >= b.At && x.At < to {
				in = append(in, x)
			}
		}
		out[i] = Phase{Name: b.Label, From: b.At, To: to, Summary: Summarize(in)}
	}
	return out
}
