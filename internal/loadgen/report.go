package loadgen

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
)

// FormatDuration is a latency in the unit that reads best: microseconds below a millisecond, one decimal below ten.
func FormatDuration(d time.Duration) string {
	switch {
	case d <= 0:
		return "-"
	case d < time.Millisecond:
		return fmt.Sprintf("%dµs", d.Microseconds())
	case d < 10*time.Millisecond:
		return fmt.Sprintf("%.1fms", float64(d)/float64(time.Millisecond))
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.2fs", d.Seconds())
}

// elapsed is a time since the start of the run, in seconds.
func elapsed(d time.Duration) string {
	return strconv.FormatFloat(d.Round(100*time.Millisecond).Seconds(), 'f', -1, 64) + "s"
}

func providers(m map[string]int) string {
	if len(m) == 0 {
		return "-"
	}
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	slices.Sort(names)
	parts := make([]string, len(names))
	for i, k := range names {
		parts[i] = fmt.Sprintf("%s %d", k, m[k])
	}
	return strings.Join(parts, ", ")
}

func percent(r float64) string {
	// Rounding 99.96% up to 100.0% would hide the one failure the table exists to show.
	p := r * 100
	if r < 1 && p >= 99.95 {
		return "99.9%"
	}
	return fmt.Sprintf("%.1f%%", p)
}

// WriteTimeline prints one line for each bucket, and says on the line where a marker falls.
func WriteTimeline(w io.Writer, buckets []Bucket, width time.Duration, markers []Marker) {
	fmt.Fprintf(w, "%7s %6s %6s %6s %8s %8s  %s\n", "time", "sent", "ok", "failed", "p50", "p99", "answered by")
	for _, b := range buckets {
		var notes []string
		for _, m := range markers {
			if m.At >= b.Start && m.At < b.Start+width {
				notes = append(notes, "<- "+m.Label)
			}
		}
		line := fmt.Sprintf("%7s %6d %6d %6d %8s %8s  %s %s", elapsed(b.Start), b.Total, b.OK, b.Total-b.OK,
			FormatDuration(b.P50), FormatDuration(b.P99), providers(b.ByProvider), strings.Join(notes, " "))
		fmt.Fprintln(w, strings.TrimRight(line, " "))
	}
}

// WritePhases prints one line for each phase of the run.
func WritePhases(w io.Writer, phases []Phase) {
	fmt.Fprintf(w, "%-16s %-11s %7s %8s %8s %8s  %s\n", "phase", "from-to", "sent", "success", "p50", "p99", "answered by")
	for _, p := range phases {
		fmt.Fprintf(w, "%-16s %-11s %7d %8s %8s %8s  %s\n", p.Name, elapsed(p.From)+"-"+elapsed(p.To),
			p.Total, percent(p.SuccessRate()), FormatDuration(p.P50), FormatDuration(p.P99), providers(p.ByProvider))
	}
}
