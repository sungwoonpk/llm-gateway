package loadgen

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestFormatDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0: "-", 450 * time.Microsecond: "450µs", 2500 * time.Microsecond: "2.5ms", 44 * time.Millisecond: "44ms",
		999 * time.Millisecond: "999ms", 1500 * time.Millisecond: "1.50s",
	} {
		if got := FormatDuration(d); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
}

func TestOneFailureIsNeverRoundedAway(t *testing.T) {
	if got := percent(1); got != "100.0%" {
		t.Fatal(got)
	}
	if got := percent(1999.0 / 2000); got != "99.9%" {
		t.Fatalf("one failure in two thousand shows as %q", got)
	}
	if got := percent(0.5); got != "50.0%" {
		t.Fatal(got)
	}
}

func TestTheTimelineAndPhasesNameTheirMarkers(t *testing.T) {
	var samples []Sample
	for i := 0; i < 6; i++ {
		s := Sample{At: time.Duration(i) * time.Second, Status: 200, Provider: "a", Latency: ms(10)}
		if i >= 3 {
			s.Provider = "b"
		}
		samples = append(samples, s)
	}
	markers := []Marker{{3 * time.Second, "a is down"}}
	var buf bytes.Buffer
	WriteTimeline(&buf, Buckets(samples, time.Second, 6*time.Second), time.Second, markers)
	WritePhases(&buf, Phases(samples, markers, 6*time.Second))
	out := buf.String()
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 1+6+1+2 {
		t.Fatalf("%d lines:\n%s", len(lines), out)
	}
	if !strings.HasPrefix(strings.TrimSpace(lines[1]), "0s") {
		t.Fatalf("the first second is 0s:\n%s", out)
	}
	if !strings.Contains(lines[4], "<- a is down") || strings.Contains(lines[3], "<-") || !strings.Contains(lines[4], "b 1") {
		t.Fatalf("the marker belongs on the line of the second it happened in:\n%s", out)
	}
	if !strings.Contains(lines[9], "a is down") || !strings.Contains(lines[9], "3s-6s") || !strings.Contains(lines[8], "a 3") {
		t.Fatalf("phases:\n%s", out)
	}
}
