package metrics

import (
	"encoding/json"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

// The dashboard is a file, and nothing but this test would notice when a metric it queries is renamed or a label it
// groups by is dropped: Grafana would just draw an empty panel.

const dashboardPath = "../../examples/compose/grafana/dashboards/llm-gateway.json"

type dashboard struct {
	UID    string `json:"uid"`
	Panels []struct {
		Title   string `json:"title"`
		Type    string `json:"type"`
		Targets []struct {
			Expr   string `json:"expr"`
			Legend string `json:"legendFormat"`
		} `json:"targets"`
	} `json:"panels"`
}

func loadDashboard(t *testing.T) dashboard {
	t.Helper()
	b, err := os.ReadFile(dashboardPath)
	if err != nil {
		t.Fatal(err)
	}
	var d dashboard
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatalf("the dashboard is not valid JSON: %v", err)
	}
	return d
}

// everything calls each method once, so that every metric has a series and shows up in a gather.
func everything() *Metrics {
	m := New()
	m.ObserveRequest(Request{Team: "t", Model: "m", Provider: "p", Status: 200, Outcome: "ok", Duration: time.Millisecond, TTFT: time.Millisecond,
		Fallback: true, PromptTokens: 1, CompletionTokens: 1, CostUSD: 1})
	m.Inflight(1)
	m.Attempt("p", "ok", time.Millisecond)
	m.Skipped("p", "circuit_open")
	m.BreakerChanged("p", 1, "open")
	m.Limited("t", "", "requests")
	m.ConfigReload("ok")
	m.Gauge("limiter_degraded", "x", func() float64 { return 0 })
	return m
}

func families(t *testing.T, m *Metrics) map[string]map[string]bool {
	t.Helper()
	mfs, err := m.registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]bool{}
	for _, mf := range mfs {
		labels := map[string]bool{"le": true}
		for _, metric := range mf.Metric {
			for _, l := range metric.Label {
				labels[l.GetName()] = true
			}
		}
		out[mf.GetName()] = labels
	}
	return out
}

var (
	metricName = regexp.MustCompile(`llm_gateway_[a-z_]+`)
	byClause   = regexp.MustCompile(`by \(([^)]*)\)`)
	selector   = regexp.MustCompile(`[{,]\s*([a-z_]+)\s*(?:=~|!=|=)`)
	legendRef  = regexp.MustCompile(`\{\{\s*([a-z_]+)\s*\}\}`)
	suffixes   = []string{"_bucket", "_sum", "_count"}
)

func baseName(n string) string {
	for _, s := range suffixes {
		if strings.HasSuffix(n, s) {
			return strings.TrimSuffix(n, s)
		}
	}
	return n
}

func TestEveryQueryOfTheDashboardUsesAMetricTheGatewayHas(t *testing.T) {
	d := loadDashboard(t)
	fam := families(t, everything())
	queries := 0
	for _, p := range d.Panels {
		for _, tg := range p.Targets {
			queries++
			names := metricName.FindAllString(tg.Expr, -1)
			if len(names) == 0 {
				t.Errorf("panel %q: the query %q uses no gateway metric", p.Title, tg.Expr)
			}
			known := map[string]bool{}
			for _, n := range names {
				f, ok := fam[n]
				if !ok {
					f, ok = fam[baseName(n)]
				}
				if !ok {
					t.Errorf("panel %q: %s is not a metric of the gateway", p.Title, n)
					continue
				}
				for l := range f {
					known[l] = true
				}
			}
			var used []string
			for _, m := range byClause.FindAllStringSubmatch(tg.Expr, -1) {
				for _, l := range strings.Split(m[1], ",") {
					used = append(used, strings.TrimSpace(l))
				}
			}
			for _, m := range selector.FindAllStringSubmatch(tg.Expr, -1) {
				used = append(used, m[1])
			}
			for _, m := range legendRef.FindAllStringSubmatch(tg.Legend, -1) {
				used = append(used, m[1])
			}
			for _, l := range used {
				if l != "" && !known[l] {
					t.Errorf("panel %q: the label %q is not on %v, in %q", p.Title, l, names, tg.Expr)
				}
			}
		}
	}
	if queries < 15 {
		t.Fatalf("only %d queries found: is the parsing broken?", queries)
	}
}

func TestTheDashboardHasEveryMetricWorthLookingAt(t *testing.T) {
	// A metric nobody charts is a metric nobody notices breaking. These are the ones the gateway exists to show.
	d := loadDashboard(t)
	var all strings.Builder
	for _, p := range d.Panels {
		for _, tg := range p.Targets {
			all.WriteString(tg.Expr + "\n")
		}
	}
	var missing []string
	for n := range families(t, everything()) {
		if strings.HasPrefix(n, Prefix) && !strings.Contains(all.String(), n) {
			missing = append(missing, n)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("metrics with no panel: %v", missing)
	}
}

func TestTheDashboardIsWellFormed(t *testing.T) {
	d := loadDashboard(t)
	if d.UID != "llm-gateway" {
		t.Fatalf("uid %q", d.UID)
	}
	seen := map[string]bool{}
	for _, p := range d.Panels {
		if p.Title == "" || p.Type == "" {
			t.Errorf("a panel has no title or type: %+v", p)
		}
		if seen[p.Title] {
			t.Errorf("two panels are called %q", p.Title)
		}
		seen[p.Title] = true
	}
}
